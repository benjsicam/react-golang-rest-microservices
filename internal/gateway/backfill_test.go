package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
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
	// rejects is a post whose comments SetPostVisibility refuses to write
	rejects string
}

func (f *backfillComments) ListComments(_ context.Context, in *commentsv1.ListCommentsRequest, _ ...grpc.CallOption) (*commentsv1.ListCommentsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.lists++

	var where struct {
		PostAuthorID *string `json:"postAuthorId"`
		ID           struct {
			Gt string `json:"gt"`
		} `json:"id"`
	}

	var fields map[string]any
	if json.Unmarshal([]byte(in.GetQuery().GetWhere()), &fields) != nil || json.Unmarshal([]byte(in.GetQuery().GetWhere()), &where) != nil ||
		!isNull(fields, "postAuthorId") || len(fields) > 2 || !slices.Contains([]string{"", `[{"id":"asc"}]`}, in.GetQuery().GetOrderBy()) {
		return nil, status.Error(codes.InvalidArgument, "unexpected query "+in.GetQuery().GetWhere()+" "+in.GetQuery().GetOrderBy())
	}

	rows := slices.SortedFunc(slices.Values(f.rows), func(a, b *commentsv1.Comment) int { return strings.Compare(a.GetId(), b.GetId()) })
	response := &commentsv1.ListCommentsResponse{}

	for _, row := range rows {
		if row.GetPostAuthorId() == "" && row.GetId() > where.ID.Gt && len(response.GetEdges()) < int(in.GetQuery().GetPageSize()) {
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

	// The service refuses an empty author too
	if in.GetPostId() == f.rejects || in.GetPostAuthorId() == "" {
		return nil, status.Error(codes.InvalidArgument, "rejected")
	}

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
	// failing is the post whose reads fail, every post's when empty
	failing string
	gets    int
	// changed runs after the first read of a post, as a publish or unpublish that runs while the backfill has read it
	changed func(id string)
	read    map[string]bool
}

func (f *backfillPosts) GetPost(_ context.Context, in *postsv1.GetPostRequest, _ ...grpc.CallOption) (*postsv1.GetPostResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.gets++

	if f.fails > 0 && (f.failing == "" || f.failing == in.GetId()) {
		f.fails--

		return nil, status.Error(codes.Unavailable, "unavailable")
	}

	post, ok := f.posts[in.GetId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}

	response := &postsv1.GetPostResponse{Post: &postsv1.Post{Id: post.GetId(), AuthorId: post.GetAuthorId(), Published: post.GetPublished()}}

	if f.changed != nil && !f.read[in.GetId()] {
		f.read = map[string]bool{in.GetId(): true}
		f.changed(in.GetId())
	}

	return response, nil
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
		&commentsv1.Comment{Id: "c6"},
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

	assert.Equal(t, []visibility{{"c1", "alice", true}, {"c2", "alice", true}, {"c3", "bob", false}, {"c5", "bob", false}, {"c6", "", false}}, got)
}

func TestBackfillCommentVisibilityIsOneQueryOnceEveryCommentHasItsPostAuthor(t *testing.T) {
	g, comments, posts := newBackfillGateway(t, nil, &commentsv1.Comment{Id: "c1", PostId: "p1", PostAuthorId: "bob"})

	count, err := g.BackfillCommentVisibility(t.Context())

	require.NoError(t, err)
	assert.Zero(t, count)
	assert.Equal(t, 1, comments.lists)
	assert.Zero(t, posts.gets)
}

func TestBackfillCommentVisibilityGoesThroughEveryPagePastCommentsLeftWithoutAuthor(t *testing.T) {
	posts := map[string]*postsv1.Post{}
	rows := []*commentsv1.Comment{}

	// A first page of comments that stay without their post author, then the comments of other posts
	for i := range backfillPageSize {
		rows = append(rows, &commentsv1.Comment{Id: fmt.Sprintf("c0-%03d", i), PostId: "p0"})
	}

	for i := range 5 {
		id := fmt.Sprintf("p%d", i+1)
		rows = append(rows, &commentsv1.Comment{Id: "c" + id, PostId: id})
	}

	for _, row := range rows {
		posts[row.GetPostId()] = &postsv1.Post{Id: row.GetPostId(), AuthorId: "alice", Published: true}
	}

	g, comments, _ := newBackfillGateway(t, posts, rows...)
	comments.keeps = "p0"

	count, err := g.BackfillCommentVisibility(t.Context())

	require.NoError(t, err)
	assert.Equal(t, 6, count)
	assert.Equal(t, 2, comments.lists)

	left := 0
	for _, row := range comments.rows {
		if row.GetPostAuthorId() == "" {
			assert.Equal(t, "p0", row.GetPostId())

			left++
		}
	}

	assert.Equal(t, backfillPageSize, left)
}

// A publish or unpublish that runs between the backfill's read of the post and its write changes the post, then the
// visibility of its comments: the backfill's write, which comes after, must not leave them as the post was before.
func TestBackfillCommentVisibilityWritesAgainWhenThePostChangesMeanwhile(t *testing.T) {
	for _, published := range []bool{true, false} {
		g, comments, posts := newBackfillGateway(t,
			map[string]*postsv1.Post{"p1": {Id: "p1", AuthorId: "alice", Published: published}},
			&commentsv1.Comment{Id: "c1", PostId: "p1"},
		)
		posts.changed = func(id string) {
			post := posts.posts[id]
			post.Published = !post.Published
			// What the publish or unpublish writes, after changing the post
			comments.rows[0].PostDraft, comments.rows[0].PostAuthorId = !post.GetPublished(), post.GetAuthorId()
		}

		_, err := g.BackfillCommentVisibility(t.Context())

		require.NoError(t, err)
		assert.Equal(t, published, comments.rows[0].GetPostDraft(), "a post published at first: %v", published)
		assert.Equal(t, 3, posts.gets, "read, read again after the write that it undid, and once more after writing again")
	}
}

func TestBackfillCommentVisibilityLeavesAPostThatFailsForTheNextAttempt(t *testing.T) {
	g, comments, _ := newBackfillGateway(t,
		map[string]*postsv1.Post{"p1": {Id: "p1", AuthorId: "alice", Published: true}, "p2": {Id: "p2", AuthorId: "bob", Published: true}},
		&commentsv1.Comment{Id: "c1", PostId: "p1"},
		&commentsv1.Comment{Id: "c2", PostId: "p2"},
	)
	comments.rejects = "p1"

	var logs bytes.Buffer
	g.logger = slog.New(slog.NewJSONHandler(&logs, nil))

	count, err := g.BackfillCommentVisibility(t.Context())

	require.EqualError(t, err, "posts left to bring their comments in line with: 1")
	assert.Equal(t, 1, count)
	assert.Empty(t, comments.rows[0].GetPostAuthorId())
	assert.Equal(t, "bob", comments.rows[1].GetPostAuthorId())
	assert.Contains(t, logs.String(), `"msg":"Failed to bring the comments of a post in line with it; trying again later","post":"p1"`)
}

func TestBackfillCommentVisibilityLeavesTheCommentsOfAPostWithoutAnAuthorAsTheyAre(t *testing.T) {
	g, comments, _ := newBackfillGateway(t,
		map[string]*postsv1.Post{"draft": {Id: "draft"}, "published": {Id: "published", Published: true}},
		&commentsv1.Comment{Id: "c1", PostId: "draft"},
		&commentsv1.Comment{Id: "c2", PostId: "published"},
	)

	var logs bytes.Buffer
	g.logger = slog.New(slog.NewJSONHandler(&logs, nil))

	count, err := g.BackfillCommentVisibility(t.Context())

	require.NoError(t, err)
	assert.Equal(t, 2, count)

	for _, row := range comments.rows {
		assert.Empty(t, row.GetPostAuthorId(), row.GetId())
		assert.False(t, row.GetPostDraft(), row.GetId())
	}

	assert.Contains(t, logs.String(), `"msg":"A draft without an author: its older comments are left as they are","post":"draft"`)
	assert.Equal(t, 1, strings.Count(logs.String(), "without an author"))
}

func TestBackfillCommentVisibilityStopsAtOnceWhileAServiceIsDown(t *testing.T) {
	g, _, posts := newBackfillGateway(t, nil, &commentsv1.Comment{Id: "c1", PostId: "p1"}, &commentsv1.Comment{Id: "c2", PostId: "p2"})
	posts.fails = 1_000

	_, err := g.BackfillCommentVisibility(t.Context())

	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Equal(t, 1, posts.gets)
}

// When the post cannot be read back after a write, the write may have undone a publish or unpublish that ran
// meanwhile, and the comments no longer lack their post author: the next attempt must read that post back all the same.
func TestRunCommentVisibilityBackfillReadsBackAPostThatItCouldNotAfterWriting(t *testing.T) {
	retry := BackfillRetry
	BackfillRetry = time.Millisecond
	t.Cleanup(func() { BackfillRetry = retry })

	g, comments, posts := newBackfillGateway(t,
		map[string]*postsv1.Post{"p1": {Id: "p1", AuthorId: "alice", Published: true}},
		&commentsv1.Comment{Id: "c1", PostId: "p1"},
	)
	posts.changed = func(id string) {
		// An unpublish that runs meanwhile: it changes the post, then hides its comments
		posts.posts[id].Published = false
		comments.rows[0].PostDraft, comments.rows[0].PostAuthorId = true, "alice"
		// The read after the backfill's write, which shows them again, fails
		posts.fails, posts.failing = 1, id
	}

	g.RunCommentVisibilityBackfill(t.Context())

	assert.True(t, comments.rows[0].GetPostDraft())
	assert.Equal(t, 4, posts.gets, "read, the read back that failed, then read, write and read back")
}

func TestRunCommentVisibilityBackfillTriesAgainUntilItIsDone(t *testing.T) {
	retry := BackfillRetry
	BackfillRetry = time.Millisecond
	t.Cleanup(func() { BackfillRetry = retry })

	g, comments, posts := newBackfillGateway(t, map[string]*postsv1.Post{"p1": {Id: "p1", AuthorId: "alice", Published: true}}, &commentsv1.Comment{Id: "c1", PostId: "p1"})
	posts.fails = 2

	g.RunCommentVisibilityBackfill(t.Context())

	// Two failures, then the read and the read again after writing
	assert.Equal(t, 4, posts.gets)
	assert.Equal(t, "alice", comments.rows[0].GetPostAuthorId())
}

func TestRunCommentVisibilityBackfillCountsThePostsOfEveryAttempt(t *testing.T) {
	retry := BackfillRetry
	BackfillRetry = time.Millisecond
	t.Cleanup(func() { BackfillRetry = retry })

	g, _, posts := newBackfillGateway(t,
		map[string]*postsv1.Post{"p1": {Id: "p1", AuthorId: "alice", Published: true}, "p2": {Id: "p2", AuthorId: "alice", Published: true}},
		&commentsv1.Comment{Id: "c1", PostId: "p1"},
		&commentsv1.Comment{Id: "c2", PostId: "p2"},
	)
	posts.fails, posts.failing = 1, "p2"

	var logs bytes.Buffer
	g.logger = slog.New(slog.NewJSONHandler(&logs, nil))

	g.RunCommentVisibilityBackfill(t.Context())

	assert.Contains(t, logs.String(), `"msg":"Brought older comments in line with their posts","posts":2`)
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
