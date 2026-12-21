//go:build integration

package posts_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/testenv"
	"github.com/benjsicam/react-golang-rest-microservices/internal/posts"
	"github.com/benjsicam/react-golang-rest-microservices/internal/posts/migrations"
)

// TestSearchFeed checks the outbox the trigger fills, as search-svc reads it: every change in order, each with its
// record as it is now, until acknowledged.
func TestSearchFeed(t *testing.T) {
	database := testenv.Database(t, migrations.FS)
	conn := testenv.Serve(t, func(server *grpc.Server) {
		postsv1.RegisterPostServiceServer(server, posts.NewServer(database))
		searchv1.RegisterSearchFeedServiceServer(server, posts.NewSearchFeed(database))
	})
	client := postsv1.NewPostServiceClient(conn)
	feed := searchv1.NewSearchFeedServiceClient(conn)
	ctx := context.Background()

	list := func(t *testing.T) []*searchv1.SearchChange {
		t.Helper()

		response, err := feed.ListSearchChanges(ctx, &searchv1.ListSearchChangesRequest{})
		require.NoError(t, err)

		return response.GetChanges()
	}
	ack := func(t *testing.T, changes ...*searchv1.SearchChange) {
		t.Helper()

		sequences := make([]int64, len(changes))
		for i, change := range changes {
			sequences[i] = change.GetSequence()
		}

		_, err := feed.AckSearchChanges(ctx, &searchv1.AckSearchChangesRequest{Sequences: sequences})
		require.NoError(t, err)
	}
	update := func(t *testing.T, post *postsv1.Post, paths ...string) {
		t.Helper()

		_, err := client.UpdatePost(ctx, &postsv1.UpdatePostRequest{Post: post, UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}, ActorId: alice})
		require.NoError(t, err)
	}

	created, err := client.CreatePost(ctx, &postsv1.CreatePostRequest{Title: "Change feeds", Body: "An outbox", AuthorId: alice})
	require.NoError(t, err)

	id := created.GetPost().GetId()

	t.Run("a new record is queued with its document", func(t *testing.T) {
		changes := list(t)
		require.Len(t, changes, 1)
		assert.Equal(t, id, changes[0].GetId())

		document := changes[0].GetDocument()
		require.NotNil(t, document)
		assert.Equal(t, searchv1.RecordType_RECORD_TYPE_POST, document.GetType())
		assert.True(t, document.GetDraft(), "a draft")
		assert.Equal(t, alice, document.GetOwnerId())
		assert.Equal(t, "Change feeds", document.GetTitle())
		assert.Equal(t, "An outbox", document.GetBody())

		ack(t, changes...)
		assert.Empty(t, list(t))
	})

	t.Run("each change is queued in order, with the record as it is now", func(t *testing.T) {
		update(t, &postsv1.Post{Id: id, Published: true}, "published")
		update(t, &postsv1.Post{Id: id, Title: "Change feeds, again"}, "title")

		changes := list(t)
		require.Len(t, changes, 2)
		assert.Less(t, changes[0].GetSequence(), changes[1].GetSequence())

		for _, change := range changes {
			assert.False(t, change.GetDocument().GetDraft())
			assert.Equal(t, "Change feeds, again", change.GetDocument().GetTitle())
		}

		// Only what is acknowledged leaves the queue, whatever its place in it
		ack(t, changes[1])
		assert.Equal(t, []int64{changes[0].GetSequence()}, sequences(list(t)))
		ack(t, changes[0])
	})

	t.Run("a deleted record is queued without a document", func(t *testing.T) {
		_, err := client.DeletePosts(ctx, &postsv1.DeletePostsRequest{Where: `{"id":"` + id + `"}`})
		require.NoError(t, err)

		changes := list(t)
		require.Len(t, changes, 1)
		assert.Equal(t, id, changes[0].GetId())
		assert.Nil(t, changes[0].GetDocument())
		ack(t, changes...)
	})

	t.Run("a reindex queues every record", func(t *testing.T) {
		for _, title := range []string{"First", "Second"} {
			_, err := client.CreatePost(ctx, &postsv1.CreatePostRequest{Title: title, AuthorId: bob, Published: true})
			require.NoError(t, err)
		}

		ack(t, list(t)...)

		queued, err := feed.QueueSearchReindex(ctx, &searchv1.QueueSearchReindexRequest{})
		require.NoError(t, err)

		changes := list(t)
		require.Len(t, changes, 2)
		assert.Equal(t, "First", changes[0].GetDocument().GetTitle(), "oldest first")
		assert.Equal(t, queued.GetLastSequence(), changes[1].GetSequence())
	})

	t.Run("pages", func(t *testing.T) {
		response, err := feed.ListSearchChanges(ctx, &searchv1.ListSearchChangesRequest{PageSize: 1})
		require.NoError(t, err)
		assert.Len(t, response.GetChanges(), 1)

		_, err = feed.ListSearchChanges(ctx, &searchv1.ListSearchChangesRequest{PageSize: 1001})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	})
}

func sequences(changes []*searchv1.SearchChange) []int64 {
	result := make([]int64, len(changes))
	for i, change := range changes {
		result[i] = change.GetSequence()
	}

	return result
}
