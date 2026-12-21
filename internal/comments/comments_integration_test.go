//go:build integration

package comments_test

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	commonv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/common/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/comments"
	"github.com/benjsicam/react-golang-rest-microservices/internal/comments/migrations"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/store"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/testenv"
)

const (
	alice = "0193b3a4-7c1e-7cc0-8000-00000000000a"
	bob   = "0193b3a4-7c1e-7cc0-8000-00000000000b"
	post  = "0193b3a4-7c1e-7cc0-8000-0000000000aa"
	other = "0193b3a4-7c1e-7cc0-8000-0000000000bb"
)

func TestComments(t *testing.T) {
	database := testenv.Database(t, migrations.FS)
	conn := testenv.Serve(t, func(server *grpc.Server) {
		commentsv1.RegisterCommentServiceServer(server, comments.NewServer(database))
	})
	client := commentsv1.NewCommentServiceClient(conn)
	ctx := context.Background()

	create := func(text, author, post string) *commentsv1.Comment {
		response, err := client.CreateComment(ctx, &commentsv1.CreateCommentRequest{Text: text, AuthorId: author, PostId: post})
		require.NoError(t, err)

		return response.GetComment()
	}

	first := create("First!", alice, post)
	create("Nice post", bob, post)
	create("Elsewhere", bob, other)

	page, err := client.ListComments(ctx, &commentsv1.ListCommentsRequest{Query: &commonv1.Query{Where: `{"postId":"` + post + `"}`}})
	require.NoError(t, err)
	require.Len(t, page.GetEdges(), 2)
	assert.Equal(t, "First!", page.GetEdges()[0].GetNode().GetText())
	assert.Equal(t, alice, page.GetEdges()[0].GetNode().GetAuthorId())
	assert.Equal(t, post, page.GetEdges()[0].GetNode().GetPostId())

	mask := &fieldmaskpb.FieldMask{Paths: []string{"text"}}

	_, err = client.UpdateComment(ctx, &commentsv1.UpdateCommentRequest{Comment: &commentsv1.Comment{Id: first.GetId(), Text: "Hijacked"}, UpdateMask: mask, ActorId: bob})
	assert.Equal(t, codes.PermissionDenied, status.Code(err))

	updated, err := client.UpdateComment(ctx, &commentsv1.UpdateCommentRequest{Comment: &commentsv1.Comment{Id: first.GetId(), Text: "First, edited"}, UpdateMask: mask, ActorId: alice})
	require.NoError(t, err)
	assert.Equal(t, "First, edited", updated.GetComment().GetText())
	assert.EqualValues(t, 1, updated.GetComment().GetVersion())

	count, err := client.CountComments(ctx, &commentsv1.CountCommentsRequest{Where: `{"authorId":"` + bob + `"}`})
	require.NoError(t, err)
	assert.EqualValues(t, 2, count.GetCount())

	deleted, err := client.DeleteComments(ctx, &commentsv1.DeleteCommentsRequest{Where: `{"postId":"` + post + `"}`})
	require.NoError(t, err)
	assert.EqualValues(t, 2, deleted.GetCount())

	batch, err := client.BatchGetComments(ctx, &commentsv1.BatchGetCommentsRequest{Ids: []string{first.GetId()}})
	require.NoError(t, err)
	assert.Empty(t, batch.GetComments())
}

func TestPostVisibility(t *testing.T) {
	database := testenv.Database(t, migrations.FS)
	conn := testenv.Serve(t, func(server *grpc.Server) {
		commentsv1.RegisterCommentServiceServer(server, comments.NewServer(database))
	})
	client := commentsv1.NewCommentServiceClient(conn)
	ctx := context.Background()

	// Batches of 2, so that the 5 comments take 3
	batchSize := store.DeleteBatchSize
	store.DeleteBatchSize = 2

	t.Cleanup(func() { store.DeleteBatchSize = batchSize })

	var ids []string

	for range 5 {
		response, err := client.CreateComment(ctx, &commentsv1.CreateCommentRequest{Text: "Hi", AuthorId: bob, PostId: post, PostAuthorId: alice})
		require.NoError(t, err)
		assert.False(t, response.GetComment().GetPostDraft())
		assert.Equal(t, alice, response.GetComment().GetPostAuthorId())

		ids = append(ids, response.GetComment().GetId())
	}

	elsewhere, err := client.CreateComment(ctx, &commentsv1.CreateCommentRequest{Text: "Hi", AuthorId: bob, PostId: other, PostDraft: true, PostAuthorId: bob})
	require.NoError(t, err)
	assert.True(t, elsewhere.GetComment().GetPostDraft())

	// Cached now: SetPostVisibility must uncache it
	_, err = client.GetComment(ctx, &commentsv1.GetCommentRequest{Id: ids[0]})
	require.NoError(t, err)

	visible := func(viewer string) int32 {
		where := `{"OR":[{"postDraft":false},{"postAuthorId":"` + viewer + `"}]}`
		count, err := client.CountComments(ctx, &commentsv1.CountCommentsRequest{Where: where})
		require.NoError(t, err)

		return count.GetCount()
	}

	assert.EqualValues(t, 5, visible(alice))
	assert.EqualValues(t, 6, visible(bob))

	set, err := client.SetPostVisibility(ctx, &commentsv1.SetPostVisibilityRequest{PostId: post, PostDraft: true, PostAuthorId: alice})
	require.NoError(t, err)
	assert.EqualValues(t, 5, set.GetCount())

	cached, err := client.GetComment(ctx, &commentsv1.GetCommentRequest{Id: ids[0]})
	require.NoError(t, err)
	assert.True(t, cached.GetComment().GetPostDraft())
	assert.EqualValues(t, 0, cached.GetComment().GetVersion(), "not a change of the comment")

	assert.EqualValues(t, 5, visible(alice))
	assert.EqualValues(t, 1, visible(bob))

	_, err = client.SetPostVisibility(ctx, &commentsv1.SetPostVisibilityRequest{PostId: post, PostDraft: false, PostAuthorId: alice})
	require.NoError(t, err)
	assert.EqualValues(t, 6, visible(bob))

	_, err = client.SetPostVisibility(ctx, &commentsv1.SetPostVisibilityRequest{PostId: "nope", PostAuthorId: alice})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

// The comments service answers the queries of the gateway's backfill (gateway.BackfillCommentVisibility): the
// comments without a post author, in pages by id, each after the last id of the one before; SetPostVisibility gives
// them their post's author, which takes them out of the filter.
func TestCommentsWithoutPostAuthor(t *testing.T) {
	database := testenv.Database(t, migrations.FS)
	conn := testenv.Serve(t, func(server *grpc.Server) {
		commentsv1.RegisterCommentServiceServer(server, comments.NewServer(database))
	})
	client := commentsv1.NewCommentServiceClient(conn)
	ctx := context.Background()

	older := []string{}

	for range 2 {
		created, err := client.CreateComment(ctx, &commentsv1.CreateCommentRequest{Text: "Hi", AuthorId: bob, PostId: post})
		require.NoError(t, err)

		older = append(older, created.GetComment().GetId())
	}

	slices.Sort(older)

	_, err := client.CreateComment(ctx, &commentsv1.CreateCommentRequest{Text: "Hi", AuthorId: bob, PostId: other, PostAuthorId: alice})
	require.NoError(t, err)

	without := func(where string) []string {
		page, err := client.ListComments(ctx, &commentsv1.ListCommentsRequest{Query: &commonv1.Query{Where: where, OrderBy: `[{"id":"asc"}]`, PageSize: 100}})
		require.NoError(t, err)

		ids := []string{}
		for _, edge := range page.GetEdges() {
			ids = append(ids, edge.GetNode().GetId())
		}

		return ids
	}

	assert.Equal(t, older, without(`{"postAuthorId":null}`))
	assert.Equal(t, older[1:], without(`{"postAuthorId":null,"id":{"gt":"`+older[0]+`"}}`))

	_, err = client.SetPostVisibility(ctx, &commentsv1.SetPostVisibilityRequest{PostId: post, PostDraft: true, PostAuthorId: alice})
	require.NoError(t, err)
	assert.Empty(t, without(`{"postAuthorId":null}`))
}
