package gateway

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
)

// backfillComments keeps comments in memory, and answers the where filters that the backfill sends.
type backfillComments struct {
	commentsv1.CommentServiceClient

	mu    sync.Mutex
	rows  []*commentsv1.Comment
	lists int
	// keeps is a post whose comments SetPostVisibility leaves as they are, as a service that never should
	keeps string
}

func (f *backfillComments) ListComments(_ context.Context, in *commentsv1.ListCommentsRequest, _ ...grpc.CallOption) (*commentsv1.ListCommentsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.lists++

	var where map[string]any
	if err := json.Unmarshal([]byte(in.GetQuery().GetWhere()), &where); err != nil || len(where) != 1 || !isNull(where, "postAuthorId") {
		return nil, status.Error(codes.InvalidArgument, "unexpected where "+in.GetQuery().GetWhere())
	}

	response := &commentsv1.ListCommentsResponse{}

	for _, row := range f.rows {
		if row.GetPostAuthorId() == "" && len(response.GetEdges()) < int(in.GetQuery().GetPageSize()) {
			response.Edges = append(response.Edges, &commentsv1.CommentEdge{Node: row})
		}
	}

	return response, nil
}

// isNull is whether where has the field, as null.
func isNull(where map[string]any, field string) bool {
	value, ok := where[field]

	return ok && value == nil
}

func (f *backfillComments) SetPostVisibility(_ context.Context, in *commentsv1.SetPostVisibilityRequest, _ ...grpc.CallOption) (*commentsv1.SetPostVisibilityResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, row := range f.rows {
		if row.GetPostId() == in.GetPostId() && in.GetPostId() != f.keeps {
			row.PostDraft, row.PostAuthorId = in.GetPostDraft(), in.GetPostAuthorId()
		}
	}

	return &commentsv1.SetPostVisibilityResponse{}, nil
}

func (f *backfillComments) DeleteComments(_ context.Context, in *commentsv1.DeleteCommentsRequest, _ ...grpc.CallOption) (*commentsv1.DeleteCommentsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var where map[string]string
	if err := json.Unmarshal([]byte(in.GetWhere()), &where); err != nil || len(where) != 1 || where["postId"] == "" {
		return nil, status.Error(codes.InvalidArgument, "unexpected where "+in.GetWhere())
	}

	before := len(f.rows)
	f.rows = slices.DeleteFunc(f.rows, func(row *commentsv1.Comment) bool { return row.GetPostId() == where["postId"] })

	return &commentsv1.DeleteCommentsResponse{Count: int32(before - len(f.rows))}, nil
}

// backfillPosts answers GetPost from a map, NOT_FOUND for any other id, and fails the first fails calls.
type backfillPosts struct {
	postsv1.PostServiceClient

	mu    sync.Mutex
	posts map[string]*postsv1.Post
	fails int
	gets  int
}

func (f *backfillPosts) GetPost(_ context.Context, in *postsv1.GetPostRequest, _ ...grpc.CallOption) (*postsv1.GetPostResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.gets++

	if f.fails > 0 {
		f.fails--

		return nil, status.Error(codes.Unavailable, "unavailable")
	}

	post, ok := f.posts[in.GetId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}

	return &postsv1.GetPostResponse{Post: post}, nil
}

func newBackfillGateway(t *testing.T, posts map[string]*postsv1.Post, rows ...*commentsv1.Comment) (*Gateway, *backfillComments, *backfillPosts) {
	t.Helper()

	g, _ := newTestGateway(t)
	comments := &backfillComments{rows: rows}
	postsClient := &backfillPosts{posts: posts}
	g.clients.Comments, g.clients.Posts = comments, postsClient

	return g, comments, postsClient
}

func TestBackfillCommentVisibilityBringsOlderCommentsInLineWithTheirPosts(t *testing.T) {
	g, comments, _ := newBackfillGateway(t,
		map[string]*postsv1.Post{"draft": {Id: "draft", AuthorId: "alice"}, "published": {Id: "published", AuthorId: "bob", Published: true}},
		&commentsv1.Comment{Id: "c1", PostId: "draft"},
		&commentsv1.Comment{Id: "c2", PostId: "draft"},
		&commentsv1.Comment{Id: "c3", PostId: "published"},
		&commentsv1.Comment{Id: "c4", PostId: "gone"},
		&commentsv1.Comment{Id: "c5", PostId: "published", PostAuthorId: "bob"},
	)

	posts, err := g.BackfillCommentVisibility(t.Context())

	require.NoError(t, err)
	assert.Equal(t, 3, posts)

	type visibility struct {
		ID, Author string
		Draft      bool
	}

	got := []visibility{}
	for _, row := range comments.rows {
		got = append(got, visibility{row.GetId(), row.GetPostAuthorId(), row.GetPostDraft()})
	}

	assert.Equal(t, []visibility{{"c1", "alice", true}, {"c2", "alice", true}, {"c3", "bob", false}, {"c5", "bob", false}}, got)
}

func TestBackfillCommentVisibilityIsOneQueryOnceEveryCommentHasItsPostAuthor(t *testing.T) {
	g, comments, posts := newBackfillGateway(t, nil, &commentsv1.Comment{Id: "c1", PostId: "p1", PostAuthorId: "bob"})

	count, err := g.BackfillCommentVisibility(t.Context())

	require.NoError(t, err)
	assert.Zero(t, count)
	assert.Equal(t, 1, comments.lists)
	assert.Zero(t, posts.gets)
}

func TestBackfillCommentVisibilityGoesThroughEveryPageAndStopsOnCommentsLeftWithoutAuthor(t *testing.T) {
	published := map[string]*postsv1.Post{}
	rows := []*commentsv1.Comment{}

	for i := range backfillPageSize + 5 {
		id := "p" + string(rune('A'+i/26)) + string(rune('a'+i%26))
		published[id] = &postsv1.Post{Id: id, AuthorId: "alice", Published: true}
		rows = append(rows, &commentsv1.Comment{Id: "c" + id, PostId: id})
	}

	g, comments, _ := newBackfillGateway(t, published, rows...)
	comments.keeps = rows[0].GetPostId()

	count, err := g.BackfillCommentVisibility(t.Context())

	require.NoError(t, err)
	assert.Equal(t, backfillPageSize+5, count)
	assert.Equal(t, 3, comments.lists)

	left := []string{}
	for _, row := range comments.rows {
		if row.GetPostAuthorId() == "" {
			left = append(left, row.GetId())
		}
	}

	assert.Equal(t, []string{rows[0].GetId()}, left)
}

func TestRunCommentVisibilityBackfillTriesAgainUntilItIsDone(t *testing.T) {
	retry := BackfillRetry
	BackfillRetry = time.Millisecond
	t.Cleanup(func() { BackfillRetry = retry })

	g, comments, posts := newBackfillGateway(t, map[string]*postsv1.Post{"p1": {Id: "p1", AuthorId: "alice", Published: true}}, &commentsv1.Comment{Id: "c1", PostId: "p1"})
	posts.fails = 2

	g.RunCommentVisibilityBackfill(t.Context())

	assert.Equal(t, 3, posts.gets)
	assert.Equal(t, "alice", comments.rows[0].GetPostAuthorId())
}

func TestRunCommentVisibilityBackfillStopsWithItsContext(t *testing.T) {
	g, _, posts := newBackfillGateway(t, nil, &commentsv1.Comment{Id: "c1", PostId: "p1"})
	posts.fails = 1_000

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		g.RunCommentVisibilityBackfill(ctx)
		close(done)
	}()

	require.Eventually(t, func() bool {
		posts.mu.Lock()
		defer posts.mu.Unlock()

		return posts.gets > 0
	}, time.Second, time.Millisecond)

	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the backfill did not stop with its context")
	}
}
