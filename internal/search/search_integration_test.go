//go:build integration

package search

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	usersv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/users/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/comments"
	commentsmigrations "github.com/benjsicam/react-golang-rest-microservices/internal/comments/migrations"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/testenv"
	"github.com/benjsicam/react-golang-rest-microservices/internal/posts"
	postsmigrations "github.com/benjsicam/react-golang-rest-microservices/internal/posts/migrations"
	"github.com/benjsicam/react-golang-rest-microservices/internal/users"
	usersmigrations "github.com/benjsicam/react-golang-rest-microservices/internal/users/migrations"
)

// blog is the services whose records are searched, and a search-svc over a test index of its own.
type blog struct {
	users    usersv1.UserServiceClient
	posts    postsv1.PostServiceClient
	comments commentsv1.CommentServiceClient
	search   searchv1.SearchServiceClient
	index    *Index
	run      func()
}

func setup(t *testing.T, openSearchURL string) *blog {
	t.Helper()

	usersConn := testenv.Serve(t, func(server *grpc.Server) {
		database := testenv.Database(t, usersmigrations.FS)
		usersv1.RegisterUserServiceServer(server, users.NewServer(database))
		searchv1.RegisterSearchFeedServiceServer(server, users.NewSearchFeed(database))
	})
	postsConn := testenv.Serve(t, func(server *grpc.Server) {
		database := testenv.Database(t, postsmigrations.FS)
		postsv1.RegisterPostServiceServer(server, posts.NewServer(database))
		searchv1.RegisterSearchFeedServiceServer(server, posts.NewSearchFeed(database))
	})
	commentsConn := testenv.Serve(t, func(server *grpc.Server) {
		database := testenv.Database(t, commentsmigrations.FS)
		commentsv1.RegisterCommentServiceServer(server, comments.NewServer(database))
		searchv1.RegisterSearchFeedServiceServer(server, comments.NewSearchFeed(database))
	})

	openSearch, err := NewOpenSearch(OpenSearchConfig{URL: openSearchURL})
	require.NoError(t, err)

	logger := slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelWarn}))
	index := NewIndex(openSearch, "test-"+strings.ReplaceAll(uuid.NewString(), "-", ""), logger)

	t.Cleanup(func() {
		_ = openSearch.do(context.Background(), "indices.delete", index.Alias, http.MethodDelete, "/"+index.Alias+"-v*", nil, nil)
	})

	indexer := NewIndexer(index, []Feed{
		{Type: searchv1.RecordType_RECORD_TYPE_USER, Client: searchv1.NewSearchFeedServiceClient(usersConn)},
		{Type: searchv1.RecordType_RECORD_TYPE_POST, Client: searchv1.NewSearchFeedServiceClient(postsConn)},
		{Type: searchv1.RecordType_RECORD_TYPE_COMMENT, Client: searchv1.NewSearchFeedServiceClient(commentsConn)},
	}, logger, 50*time.Millisecond)

	searchConn := testenv.Serve(t, func(server *grpc.Server) {
		searchv1.RegisterSearchServiceServer(server, NewServer(index))
	})

	return &blog{
		users:    usersv1.NewUserServiceClient(usersConn),
		posts:    postsv1.NewPostServiceClient(postsConn),
		comments: commentsv1.NewCommentServiceClient(commentsConn),
		search:   searchv1.NewSearchServiceClient(searchConn),
		index:    index,
		run: func() {
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})

			go func() {
				defer close(done)

				assert.NoError(t, indexer.Run(ctx))
			}()

			t.Cleanup(func() {
				cancel()
				<-done
			})
		},
	}
}

func (b *blog) user(t *testing.T, name string) *usersv1.User {
	t.Helper()

	created, err := b.users.CreateUser(context.Background(), &usersv1.CreateUserRequest{Name: name, Email: strings.ToLower(strings.ReplaceAll(name, " ", ".")) + "@example.com", PasswordHash: "x"})
	require.NoError(t, err)

	return created.GetUser()
}

func (b *blog) post(t *testing.T, author *usersv1.User, title, body string, published bool) *postsv1.Post {
	t.Helper()

	created, err := b.posts.CreatePost(context.Background(), &postsv1.CreatePostRequest{Title: title, Body: body, Published: published, AuthorId: author.GetId()})
	require.NoError(t, err)

	return created.GetPost()
}

func (b *blog) comment(t *testing.T, author *usersv1.User, post *postsv1.Post, text string) *commentsv1.Comment {
	t.Helper()

	created, err := b.comments.CreateComment(context.Background(), &commentsv1.CreateCommentRequest{
		Text: text, AuthorId: author.GetId(), PostId: post.GetId(), PostDraft: !post.GetPublished(), PostAuthorId: post.GetAuthorId(),
	})
	require.NoError(t, err)

	return created.GetComment()
}

// testWriter writes the logs of search-svc to the test's.
type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))

	return len(p), nil
}

// ids are the type:id of the records a search finds.
func (b *blog) ids(request *searchv1.SearchRequest) ([]string, error) {
	response, err := b.search.Search(context.Background(), request)

	found := make([]string, len(response.GetHits()))
	for i, hit := range response.GetHits() {
		found[i] = documentID(hit.GetType(), hit.GetId())
	}

	return found, err
}

// eventually waits until a search finds what want says, as the indexer catches up (the index may not even exist at
// first).
func (b *blog) eventually(t *testing.T, request *searchv1.SearchRequest, want []string) {
	t.Helper()

	var (
		found []string
		err   error
	)

	if !assert.Eventually(t, func() bool {
		found, err = b.ids(request)

		return err == nil && slices.Equal(found, want)
	}, 20*time.Second, 100*time.Millisecond) {
		t.Fatalf("%q found %v (%v), want %v", request.GetQuery(), found, err, want)
	}
}

func texts(parts []*searchv1.HighlightPart) []string {
	result := make([]string, len(parts))
	for i, part := range parts {
		result[i] = part.GetText()
	}

	return result
}

func key(record interface{ GetId() string }, recordType searchv1.RecordType) string {
	return documentID(recordType, record.GetId())
}

const (
	post    = searchv1.RecordType_RECORD_TYPE_POST
	comment = searchv1.RecordType_RECORD_TYPE_COMMENT
	user    = searchv1.RecordType_RECORD_TYPE_USER
)

func TestSearchIntegration(t *testing.T) {
	b := setup(t, testenv.OpenSearchURL(t))
	b.run()

	ada, grace := b.user(t, "Ada Lovelace"), b.user(t, "Grace Hopper")
	guide := b.post(t, ada, "Learning OpenSearch", "A gentle tour of the search engine, from analyzers to relevance.", true)
	secret := b.post(t, ada, "Secret plans", "Nobody else may read the analytical engine plans.", false)
	praise := b.comment(t, grace, guide, "Great introduction to search engines!")
	note := b.comment(t, ada, secret, "A note on the secret engine")

	t.Run("finds posts by their words, forgiving typos and finishing the last word", func(t *testing.T) {
		b.eventually(t, &searchv1.SearchRequest{Query: "opensearch"}, []string{key(guide, post)})
		b.eventually(t, &searchv1.SearchRequest{Query: "opensaerch"}, []string{key(guide, post)})
		b.eventually(t, &searchv1.SearchRequest{Query: "learning opens"}, []string{key(guide, post)})
	})

	t.Run("finds exact phrases only as written", func(t *testing.T) {
		b.eventually(t, &searchv1.SearchRequest{Query: `"great introduction"`}, []string{key(praise, comment)})
		b.eventually(t, &searchv1.SearchRequest{Query: `"introduction great"`}, []string{})
	})

	t.Run("finds users by name, never by email", func(t *testing.T) {
		b.eventually(t, &searchv1.SearchRequest{Query: "grace"}, []string{key(grace, user)})
		b.eventually(t, &searchv1.SearchRequest{Query: "grace.hopper@example.com"}, []string{})
	})

	t.Run("finds drafts and their comments for their author only", func(t *testing.T) {
		b.eventually(t, &searchv1.SearchRequest{Query: "secret"}, []string{})
		b.eventually(t, &searchv1.SearchRequest{Query: "secret", ViewerId: grace.GetId()}, []string{})
		b.eventually(t, &searchv1.SearchRequest{Query: "secret", ViewerId: ada.GetId(), Sort: searchv1.SearchSort_SEARCH_SORT_NEWEST},
			[]string{key(note, comment), key(secret, post)})
	})

	t.Run("filters by type and author", func(t *testing.T) {
		b.eventually(t, &searchv1.SearchRequest{Query: "engine", Types: []searchv1.RecordType{comment}}, []string{key(praise, comment)})
		b.eventually(t, &searchv1.SearchRequest{Query: "engine", AuthorId: ada.GetId()}, []string{key(guide, post)})
	})

	t.Run("highlights the matches", func(t *testing.T) {
		found, err := b.search.Search(context.Background(), &searchv1.SearchRequest{Query: "opensearch tour"})
		require.NoError(t, err)
		require.Len(t, found.GetHits(), 1)

		highlights := found.GetHits()[0].GetHighlights()
		require.Len(t, highlights, 2)
		assert.Equal(t, "title", highlights[0].GetField())
		assert.Equal(t, []string{"Learning ", "OpenSearch"}, texts(highlights[0].GetParts()))
		assert.True(t, highlights[0].GetParts()[1].GetMatch())
		assert.Equal(t, "body", highlights[1].GetField())
		assert.Contains(t, texts(highlights[1].GetParts()), "tour")
	})

	t.Run("pages with cursors", func(t *testing.T) {
		first, err := b.search.Search(context.Background(), &searchv1.SearchRequest{Query: "search", PageSize: 1})
		require.NoError(t, err)
		require.Len(t, first.GetHits(), 1)
		assert.Equal(t, int64(2), first.GetTotalSize())
		require.NotEmpty(t, first.GetNextPageToken())

		second, err := b.search.Search(context.Background(), &searchv1.SearchRequest{Query: "search", PageSize: 1, PageToken: first.GetNextPageToken()})
		require.NoError(t, err)
		require.Len(t, second.GetHits(), 1)
		assert.Empty(t, second.GetNextPageToken())

		assert.ElementsMatch(t, []string{guide.GetId(), praise.GetId()}, []string{first.GetHits()[0].GetId(), second.GetHits()[0].GetId()})
	})

	t.Run("follows edits, unpublishing and deletes", func(t *testing.T) {
		_, err := b.posts.UpdatePost(context.Background(), &postsv1.UpdatePostRequest{
			Post: &postsv1.Post{Id: guide.GetId(), Title: "Mastering OpenSearch"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}}, ActorId: ada.GetId(),
		})
		require.NoError(t, err)
		b.eventually(t, &searchv1.SearchRequest{Query: "mastering"}, []string{key(guide, post)})
		b.eventually(t, &searchv1.SearchRequest{Query: "learning"}, []string{})

		// What the gateway does when a post is unpublished: its comments are hidden first
		_, err = b.comments.SetPostVisibility(context.Background(), &commentsv1.SetPostVisibilityRequest{PostId: guide.GetId(), PostDraft: true, PostAuthorId: ada.GetId()})
		require.NoError(t, err)
		b.eventually(t, &searchv1.SearchRequest{Query: "introduction"}, []string{})
		b.eventually(t, &searchv1.SearchRequest{Query: "introduction", ViewerId: ada.GetId()}, []string{key(praise, comment)})

		_, err = b.users.DeleteUsers(context.Background(), &usersv1.DeleteUsersRequest{Where: `{"id":{"equals":"` + grace.GetId() + `"}}`})
		require.NoError(t, err)
		b.eventually(t, &searchv1.SearchRequest{Query: "hopper"}, []string{})
	})
}

func TestSearchFillsANewIndexVersionAndSwapsToIt(t *testing.T) {
	url := testenv.OpenSearchURL(t)
	b := setup(t, url)

	// Records from before search-svc, and an index of an older version that searches use meanwhile
	ada := b.user(t, "Ada Lovelace")
	guide := b.post(t, ada, "Analytical engines", "Notes on the engine.", true)

	ctx := context.Background()
	old := b.index.Alias + "-v0"
	require.NoError(t, b.index.OpenSearch.create(ctx, old, definition))
	require.NoError(t, b.index.OpenSearch.updateAliases(ctx, moveAlias(b.index.Alias, nil, old)...))

	b.run()

	b.eventually(t, &searchv1.SearchRequest{Query: "analytical"}, []string{key(guide, post)})
	b.eventually(t, &searchv1.SearchRequest{Query: "lovelace"}, []string{key(ada, user)})

	aliased, err := b.index.OpenSearch.aliased(ctx, b.index.Alias)
	require.NoError(t, err)
	assert.Equal(t, []string{b.index.Name}, aliased)

	// Deleted last, a moment after searches use the new version
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		exists, err := b.index.OpenSearch.exists(ctx, old)
		require.NoError(c, err)
		assert.False(c, exists, "the old version is deleted")
	}, 10*time.Second, 100*time.Millisecond)

	// An index deleted under search-svc is created and filled again
	require.NoError(t, b.index.OpenSearch.delete(ctx, b.index.Name))
	difference := b.post(t, ada, "Difference engines", "More notes.", true)
	b.eventually(t, &searchv1.SearchRequest{Query: "engines", Sort: searchv1.SearchSort_SEARCH_SORT_NEWEST}, []string{key(difference, post), key(guide, post)})
}

// A first fill that stopped before every feed queued its records (a service down at startup, search-svc restarted) left
// the read alias on the new version already; the next start fills it again, since it was never marked filled.
func TestSearchFinishesAFillThatStopped(t *testing.T) {
	url := testenv.OpenSearchURL(t)
	b := setup(t, url)

	ada := b.user(t, "Ada Lovelace")
	guide := b.post(t, ada, "Analytical engines", "Notes on the engine.", true)

	ctx := context.Background()
	require.NoError(t, b.index.OpenSearch.create(ctx, b.index.Name, definition))
	require.NoError(t, b.index.OpenSearch.updateAliases(ctx, append(moveAlias(b.index.Alias, nil, b.index.Name), moveAlias(b.index.WriteAlias, nil, b.index.Name)...)...))

	b.run()

	b.eventually(t, &searchv1.SearchRequest{Query: "analytical"}, []string{key(guide, post)})
	b.eventually(t, &searchv1.SearchRequest{Query: "lovelace"}, []string{key(ada, user)})

	assert.Eventually(t, func() bool {
		filled, err := b.index.OpenSearch.filled(ctx, b.index.Name)

		return err == nil && filled
	}, 10*time.Second, 50*time.Millisecond, "the version is marked filled once every record is in")
}

func TestSearchIsUnavailableWithoutOpenSearch(t *testing.T) {
	openSearch, err := NewOpenSearch(OpenSearchConfig{URL: "http://127.0.0.1:1"})
	require.NoError(t, err)

	server := NewServer(NewIndex(openSearch, "blog-search", slog.New(slog.DiscardHandler)))
	conn := testenv.Serve(t, func(s *grpc.Server) { searchv1.RegisterSearchServiceServer(s, server) })

	_, err = searchv1.NewSearchServiceClient(conn).Search(context.Background(), &searchv1.SearchRequest{Query: "go"})
	assert.Equal(t, codes.Unavailable, status.Code(err))
}
