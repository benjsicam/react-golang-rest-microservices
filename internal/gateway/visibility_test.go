package gateway

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
	usersv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/users/v1"
)

type visibilityPosts struct {
	postsv1.PostServiceClient

	post      *postsv1.Post
	err       error
	updated   *postsv1.Post
	updateErr error
	calls     *[]string
	// deleted runs once a post is deleted, as when the client goes away then
	deleted func()
}

func (f *visibilityPosts) DeletePosts(context.Context, *postsv1.DeletePostsRequest, ...grpc.CallOption) (*postsv1.DeletePostsResponse, error) {
	if f.deleted != nil {
		f.deleted()
	}

	return &postsv1.DeletePostsResponse{Count: 1}, nil
}

func (f *visibilityPosts) CountPosts(context.Context, *postsv1.CountPostsRequest, ...grpc.CallOption) (*postsv1.CountPostsResponse, error) {
	return &postsv1.CountPostsResponse{}, nil
}

func (f *visibilityPosts) UpdatePost(context.Context, *postsv1.UpdatePostRequest, ...grpc.CallOption) (*postsv1.UpdatePostResponse, error) {
	*f.calls = append(*f.calls, "update")

	return &postsv1.UpdatePostResponse{Post: f.updated}, f.updateErr
}

func (f *visibilityPosts) GetPost(context.Context, *postsv1.GetPostRequest, ...grpc.CallOption) (*postsv1.GetPostResponse, error) {
	return &postsv1.GetPostResponse{Post: f.post}, f.err
}

type visibilityComments struct {
	commentsv1.CommentServiceClient

	calls         []string
	visibilityErr error
}

func (f *visibilityComments) SetPostVisibility(_ context.Context, in *commentsv1.SetPostVisibilityRequest, _ ...grpc.CallOption) (*commentsv1.SetPostVisibilityResponse, error) {
	if in.GetPostDraft() {
		f.calls = append(f.calls, "hide")
	} else {
		f.calls = append(f.calls, "show")
	}

	return &commentsv1.SetPostVisibilityResponse{}, f.visibilityErr
}

func (f *visibilityComments) DeleteComments(ctx context.Context, in *commentsv1.DeleteCommentsRequest, _ ...grpc.CallOption) (*commentsv1.DeleteCommentsResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}

	f.calls = append(f.calls, "delete "+in.GetWhere())

	return &commentsv1.DeleteCommentsResponse{Count: 1}, nil
}

func newVisibilityGateway(t *testing.T, post *postsv1.Post, postErr, visibilityErr error) (*Gateway, *visibilityComments) {
	t.Helper()

	g, _ := newTestGateway(t)
	comments := &visibilityComments{visibilityErr: visibilityErr}
	g.clients.Posts = &visibilityPosts{post: post, err: postErr, calls: &comments.calls}
	g.clients.Comments = comments

	return g, comments
}

func newComment() *commentsv1.Comment {
	return &commentsv1.Comment{Id: "c1", PostId: "p1", AuthorId: "u2"}
}

func TestRecheckCommentVisibilityTakesTheCommentBackWhenHidingFails(t *testing.T) {
	unavailable := status.Error(codes.Unavailable, "unavailable")
	g, comments := newVisibilityGateway(t, &postsv1.Post{Id: "p1", AuthorId: "u1", Published: false}, nil, unavailable)
	comment := newComment()

	err := g.recheckCommentVisibility(t.Context(), comment)

	require.ErrorIs(t, err, unavailable)
	assert.Equal(t, []string{"hide", "delete " + whereJSON(Where{"id": "c1"})}, comments.calls)
}

func TestRecheckCommentVisibilityHidesTheCommentsOfADraft(t *testing.T) {
	g, comments := newVisibilityGateway(t, &postsv1.Post{Id: "p1", AuthorId: "u1", Published: false}, nil, nil)
	comment := newComment()

	require.NoError(t, g.recheckCommentVisibility(t.Context(), comment))
	assert.Equal(t, []string{"hide"}, comments.calls)
	assert.True(t, comment.GetPostDraft())
}

func TestRecheckCommentVisibilityLeavesTheCommentsOfAPublishedPost(t *testing.T) {
	g, comments := newVisibilityGateway(t, &postsv1.Post{Id: "p1", AuthorId: "u1", Published: true}, nil, nil)
	comment := newComment()

	require.NoError(t, g.recheckCommentVisibility(t.Context(), comment))
	assert.Empty(t, comments.calls)
	assert.False(t, comment.GetPostDraft())
}

func TestRecheckCommentVisibilityTakesTheCommentBackWhenThePostCannotBeRead(t *testing.T) {
	unavailable := status.Error(codes.Unavailable, "unavailable")

	for name, c := range map[string]struct {
		postErr error
		want    string
	}{
		"deleted":    {status.Error(codes.NotFound, "Record not found."), MsgPostNotFound},
		"unreadable": {unavailable, unavailable.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			g, comments := newVisibilityGateway(t, nil, c.postErr, nil)

			err := g.recheckCommentVisibility(t.Context(), newComment())

			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
			assert.Equal(t, []string{"delete " + whereJSON(Where{"id": "c1"})}, comments.calls)
		})
	}
}

func TestRecheckCommentVisibilityShowsTheCommentsOfADraftPublishedMeanwhile(t *testing.T) {
	g, comments := newVisibilityGateway(t, &postsv1.Post{Id: "p1", AuthorId: "u1", Published: true}, nil, nil)
	comment := newComment()
	comment.PostDraft = true

	require.NoError(t, g.recheckCommentVisibility(t.Context(), comment))
	assert.Equal(t, []string{"show"}, comments.calls)
	assert.False(t, comment.GetPostDraft())
}

func unpublish(t *testing.T, g *Gateway) error {
	t.Helper()

	ctx := context.WithValue(t.Context(), userKey{}, &usersv1.User{Id: "u1"})
	published := false
	_, err := g.updatePost(ctx, &updatePostInput{IDParam: IDParam{ID: "p1"}, Body: UpdatePostInput{Published: &published}})

	return err
}

func TestUpdatePostShowsTheCommentsAgainWhenHidingThemFails(t *testing.T) {
	unavailable := status.Error(codes.Unavailable, "unavailable")
	g, comments := newVisibilityGateway(t, &postsv1.Post{Id: "p1", AuthorId: "u1", Published: true}, nil, unavailable)

	require.ErrorIs(t, unpublish(t, g), unavailable)
	assert.Equal(t, []string{"hide", "show"}, comments.calls)
}

func TestUpdatePostShowsTheCommentsAgainWhenThePostCannotChange(t *testing.T) {
	unavailable := status.Error(codes.Unavailable, "unavailable")
	g, comments := newVisibilityGateway(t, &postsv1.Post{Id: "p1", AuthorId: "u1", Published: true}, nil, nil)
	g.clients.Posts.(*visibilityPosts).updateErr = unavailable

	require.ErrorIs(t, unpublish(t, g), unavailable)
	assert.Equal(t, []string{"hide", "update", "show"}, comments.calls)
}

func TestUpdatePostHidesTheCommentsAgainOnceThePostIsADraft(t *testing.T) {
	g, comments := newVisibilityGateway(t, &postsv1.Post{Id: "p1", AuthorId: "u1", Published: true}, nil, nil)
	g.clients.Posts.(*visibilityPosts).updated = &postsv1.Post{Id: "p1", AuthorId: "u1", Published: false}

	require.NoError(t, unpublish(t, g))
	assert.Equal(t, []string{"hide", "update", "hide"}, comments.calls)
}

func TestDeletePostDeletesItsCommentsEvenWhenTheClientHasGone(t *testing.T) {
	g, comments := newVisibilityGateway(t, nil, nil, nil)
	ctx, leave := context.WithCancel(context.WithValue(t.Context(), userKey{}, &usersv1.User{Id: "u1"}))
	g.clients.Posts.(*visibilityPosts).deleted = leave

	_, err := g.deletePost(ctx, &IDParam{ID: "p1"})

	require.NoError(t, err)
	assert.Equal(t, []string{"delete " + whereJSON(Where{"postId": "p1"})}, comments.calls)
}
