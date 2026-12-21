//go:build integration

package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	mailerv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/mailer/v1"
	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	usersv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/users/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/comments"
	commentsmigrations "github.com/benjsicam/react-golang-rest-microservices/internal/comments/migrations"
	"github.com/benjsicam/react-golang-rest-microservices/internal/gateway"
	"github.com/benjsicam/react-golang-rest-microservices/internal/mailer"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/testenv"
	"github.com/benjsicam/react-golang-rest-microservices/internal/posts"
	postsmigrations "github.com/benjsicam/react-golang-rest-microservices/internal/posts/migrations"
	"github.com/benjsicam/react-golang-rest-microservices/internal/search"
	"github.com/benjsicam/react-golang-rest-microservices/internal/users"
	usersmigrations "github.com/benjsicam/react-golang-rest-microservices/internal/users/migrations"
)

// outbox keeps the mails the mailer service sends.
type outbox struct {
	mu    sync.Mutex
	mails []sentMail
}

type sentMail struct {
	To   string
	Mail mailer.Rendered
}

func (o *outbox) Send(_ context.Context, to string, mail mailer.Rendered) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.mails = append(o.mails, sentMail{To: to, Mail: mail})

	return nil
}

func (o *outbox) find(to, text string) (sentMail, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()

	for _, mail := range o.mails {
		if mail.To == to && strings.Contains(mail.Mail.Text, text) {
			return mail, true
		}
	}

	return sentMail{}, false
}

// client is a browser: it keeps cookies, and sends JSON with the CSRF header.
type client struct {
	t    *testing.T
	base string
	http *http.Client
}

type response struct {
	Status int
	Header http.Header
	Body   map[string]any
}

func (c *client) do(method, path string, body any) response {
	c.t.Helper()

	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		require.NoError(c.t, err)

		reader = bytes.NewReader(encoded)
	}

	request, err := http.NewRequestWithContext(context.Background(), method, c.base+path, reader)
	require.NoError(c.t, err)

	request.Header.Set("Content-Type", "application/json")

	result, err := c.http.Do(request)
	require.NoError(c.t, err)

	defer result.Body.Close()

	decoded := map[string]any{}
	data, _ := io.ReadAll(result.Body)

	if len(data) > 0 {
		require.NoError(c.t, json.Unmarshal(data, &decoded), string(data))
	}

	return response{Status: result.StatusCode, Header: result.Header, Body: decoded}
}

func newClient(t *testing.T, base string) *client {
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)

	return &client{t: t, base: base, http: &http.Client{Jar: jar, Timeout: 10 * time.Second}}
}

// setup serves the gateway, over every service, search-svc included, whose index is on the OpenSearch cluster at
// openSearchURL.
func setup(t *testing.T, openSearchURL string) (string, *outbox, *miniredis.Miniredis) {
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

	openSearch, err := search.NewOpenSearch(search.OpenSearchConfig{URL: openSearchURL})
	require.NoError(t, err)

	index := search.NewIndex(openSearch, "test-"+strings.ReplaceAll(uuid.NewString(), "-", ""), slog.New(slog.DiscardHandler))
	indexer := search.NewIndexer(index, []search.Feed{
		{Type: searchv1.RecordType_RECORD_TYPE_USER, Client: searchv1.NewSearchFeedServiceClient(usersConn)},
		{Type: searchv1.RecordType_RECORD_TYPE_POST, Client: searchv1.NewSearchFeedServiceClient(postsConn)},
		{Type: searchv1.RecordType_RECORD_TYPE_COMMENT, Client: searchv1.NewSearchFeedServiceClient(commentsConn)},
	}, slog.New(slog.DiscardHandler), 50*time.Millisecond)

	indexing, stopIndexing := context.WithCancel(context.Background())
	indexed := make(chan struct{})

	go func() {
		defer close(indexed)

		_ = indexer.Run(indexing)
	}()

	t.Cleanup(func() {
		stopIndexing()
		<-indexed
	})

	searchConn := testenv.Serve(t, func(server *grpc.Server) {
		searchv1.RegisterSearchServiceServer(server, search.NewServer(index))
	})

	box := &outbox{}
	renderer, err := mailer.NewRenderer()
	require.NoError(t, err)

	mailerConn := testenv.Serve(t, func(server *grpc.Server) {
		mailerv1.RegisterMailerServiceServer(server, mailer.NewServer(renderer, box, slog.New(slog.DiscardHandler)))
	})

	store := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: store.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	api, err := gateway.New(gateway.Config{
		Environment:        "test",
		AccessTokenSecret:  "access-secret",
		RefreshTokenSecret: "refresh-secret",
		JWTIssuer:          "blog",
		JWTAudience:        "blog",
		PasswordResetURL:   "http://localhost:8080/reset-password",
	}, slog.New(slog.DiscardHandler), rdb, gateway.Clients{
		Users:    usersv1.NewUserServiceClient(usersConn),
		Posts:    postsv1.NewPostServiceClient(postsConn),
		Comments: commentsv1.NewCommentServiceClient(commentsConn),
		Mailer:   mailerv1.NewMailerServiceClient(mailerConn),
		Search:   searchv1.NewSearchServiceClient(searchConn),
		Health: map[string]healthpb.HealthClient{
			"users": healthpb.NewHealthClient(usersConn), "posts": healthpb.NewHealthClient(postsConn),
			"comments": healthpb.NewHealthClient(commentsConn), "mailer": healthpb.NewHealthClient(mailerConn),
		},
	})
	require.NoError(t, err)

	server := httptest.NewServer(api)
	t.Cleanup(func() {
		api.Shutdown()
		server.Close()
		api.Wait()
	})

	return server.URL, box, store
}

func signup(t *testing.T, c *client, name, email string) string {
	t.Helper()

	created := c.do(http.MethodPost, "/auth/signup", map[string]any{"name": name, "email": email, "password": "password123", "age": 30})
	require.Equal(t, http.StatusCreated, created.Status, created.Body)

	login := c.do(http.MethodPost, "/auth/login", map[string]any{"email": email, "password": "password123"})
	require.Equal(t, http.StatusOK, login.Status, login.Body)

	return created.Body["id"].(string)
}

func TestGateway(t *testing.T) {
	// No OpenSearch: searches fail, and nothing else does
	base, box, _ := setup(t, "http://127.0.0.1:1")
	alice := newClient(t, base)
	bob := newClient(t, base)
	anonymous := newClient(t, base)

	aliceID := signup(t, alice, "Alice", "alice@example.com")
	bobID := signup(t, bob, "Bob", "bob@example.com")

	t.Run("probes", func(t *testing.T) {
		assert.Equal(t, "ok", anonymous.do(http.MethodGet, "/healthz", nil).Body["status"])

		ready := anonymous.do(http.MethodGet, "/readyz", nil)
		assert.Equal(t, http.StatusOK, ready.Status)
		assert.Equal(t, map[string]any{"users": "SERVING", "posts": "SERVING", "comments": "SERVING", "mailer": "SERVING"}, ready.Body["services"])
	})

	t.Run("search without OpenSearch", func(t *testing.T) {
		down := anonymous.do(http.MethodGet, "/search?q=anything", nil)
		assert.Equal(t, http.StatusServiceUnavailable, down.Status)
		assert.Equal(t, "SERVICE_UNAVAILABLE", down.Body["code"])
		assert.Equal(t, gateway.MsgSearchUnavailable, down.Body["message"])
	})

	t.Run("signup", func(t *testing.T) {
		require.Eventually(t, func() bool { _, ok := box.find("alice@example.com", "Alice"); return ok }, 5*time.Second, 50*time.Millisecond)

		taken := anonymous.do(http.MethodPost, "/auth/signup", map[string]any{"name": "Al", "email": "alice@example.com", "password": "password123"})
		assert.Equal(t, http.StatusBadRequest, taken.Status)
		assert.Equal(t, gateway.MsgEmailTaken, taken.Body["message"])

		invalid := anonymous.do(http.MethodPost, "/auth/signup", map[string]any{"name": "", "email": "nope", "password": "short", "extra": 1})
		assert.Equal(t, http.StatusBadRequest, invalid.Status)
		assert.Equal(t, "BAD_REQUEST", invalid.Body["code"])
		assert.Len(t, invalid.Body["message"], 4)
	})

	t.Run("login failures", func(t *testing.T) {
		wrong := anonymous.do(http.MethodPost, "/auth/login", map[string]any{"email": "alice@example.com", "password": "wrong-password"})
		assert.Equal(t, http.StatusBadRequest, wrong.Status)
		assert.Equal(t, gateway.MsgLoginFailed, wrong.Body["message"])

		unknown := anonymous.do(http.MethodPost, "/auth/login", map[string]any{"email": "nobody@example.com", "password": "password123"})
		assert.Equal(t, wrong.Body["message"], unknown.Body["message"])
	})

	t.Run("me", func(t *testing.T) {
		me := alice.do(http.MethodGet, "/me", nil)
		assert.Equal(t, "alice@example.com", me.Body["email"])

		assert.Equal(t, http.StatusUnauthorized, anonymous.do(http.MethodGet, "/me", nil).Status)

		updated := alice.do(http.MethodPatch, "/me", map[string]any{"name": "Alice A.", "age": nil})
		require.Equal(t, http.StatusOK, updated.Status, updated.Body)
		assert.Equal(t, "Alice A.", updated.Body["name"])
		assert.Nil(t, updated.Body["age"])
		require.Eventually(t, func() bool { _, ok := box.find("alice@example.com", "age"); return ok }, 5*time.Second, 50*time.Millisecond)

		user := bob.do(http.MethodGet, "/users/"+aliceID, nil)
		assert.Equal(t, "Alice A.", user.Body["name"])
		assert.NotContains(t, user.Body, "email")

		list := bob.do(http.MethodGet, "/users?q=alice&orderBy="+url.QueryEscape(`[{"name":"asc"}]`), nil)
		require.Equal(t, http.StatusOK, list.Status, list.Body)
		assert.Len(t, list.Body["data"], 1)
	})

	var draftID, postID string

	t.Run("posts", func(t *testing.T) {
		draft := alice.do(http.MethodPost, "/posts", map[string]any{"title": "Draft", "body": "Not yet", "published": false})
		require.Equal(t, http.StatusCreated, draft.Status, draft.Body)
		draftID = draft.Body["id"].(string)

		post := alice.do(http.MethodPost, "/posts?expand=author", map[string]any{"title": "Hello", "body": "World", "published": true})
		require.Equal(t, http.StatusCreated, post.Status, post.Body)
		postID = post.Body["id"].(string)
		assert.Equal(t, "Alice A.", post.Body["author"].(map[string]any)["name"])

		assert.Equal(t, float64(1), anonymous.do(http.MethodGet, "/posts/count", nil).Body["count"])
		assert.Equal(t, float64(2), alice.do(http.MethodGet, "/posts/count", nil).Body["count"])
		assert.Equal(t, http.StatusNotFound, bob.do(http.MethodGet, "/posts/"+draftID, nil).Status)
		assert.Equal(t, http.StatusOK, alice.do(http.MethodGet, "/posts/"+draftID, nil).Status)

		page := anonymous.do(http.MethodGet, "/posts?first=1&expand=author&where="+url.QueryEscape(`{"title":{"contains":"ell"}}`), nil)
		require.Equal(t, http.StatusOK, page.Status, page.Body)
		assert.Len(t, page.Body["data"], 1)

		badWhere := anonymous.do(http.MethodGet, "/posts?where="+url.QueryEscape(`{"secret":{"equals":1}}`), nil)
		assert.Equal(t, http.StatusBadRequest, badWhere.Status)

		mixed := anonymous.do(http.MethodGet, "/posts?first=1&last=1", nil)
		assert.Equal(t, gateway.MsgPageArgsMixed, mixed.Body["message"])

		assert.Equal(t, http.StatusBadRequest, anonymous.do(http.MethodGet, "/posts?unknown=1", nil).Status)

		onDraft := bob.do(http.MethodPost, "/comments", map[string]any{"text": "Peek", "postId": draftID})
		assert.Equal(t, http.StatusBadRequest, onDraft.Status)
		assert.Equal(t, gateway.MsgPostNotFound, onDraft.Body["message"])

		forbidden := bob.do(http.MethodPatch, "/posts/"+postID, map[string]any{"title": "Mine"})
		assert.Equal(t, http.StatusForbidden, forbidden.Status)

		assert.Equal(t, http.StatusNotFound, bob.do(http.MethodDelete, "/posts/"+postID, nil).Status)

		mine := alice.do(http.MethodGet, "/me/posts", nil)
		assert.Len(t, mine.Body["data"], 2)

		theirs := bob.do(http.MethodGet, "/users/"+aliceID+"/posts", nil)
		assert.Len(t, theirs.Body["data"], 1)
	})

	t.Run("comments", func(t *testing.T) {
		created := bob.do(http.MethodPost, "/comments?expand=author,post", map[string]any{"text": "Nice", "postId": postID})
		require.Equal(t, http.StatusCreated, created.Status, created.Body)
		assert.Equal(t, "Bob", created.Body["author"].(map[string]any)["name"])
		assert.Equal(t, "Hello", created.Body["post"].(map[string]any)["title"])

		list := anonymous.do(http.MethodGet, "/posts/"+postID+"/comments?expand=author&expand=post", nil)
		assert.Len(t, list.Body["data"], 1)

		assert.Equal(t, float64(1), anonymous.do(http.MethodGet, "/comments/count?q=nice", nil).Body["count"])
		assert.Len(t, alice.do(http.MethodGet, "/users/"+bobID+"/comments", nil).Body["data"], 1)

		commentID := created.Body["id"].(string)
		assert.Equal(t, http.StatusForbidden, alice.do(http.MethodPatch, "/comments/"+commentID, map[string]any{"text": "Edited"}).Status)
		assert.Equal(t, "Edited", bob.do(http.MethodPatch, "/comments/"+commentID, map[string]any{"text": "Edited"}).Body["text"])
		assert.Equal(t, http.StatusNoContent, bob.do(http.MethodDelete, "/comments/"+commentID, nil).Status)
		assert.Equal(t, http.StatusNotFound, anonymous.do(http.MethodGet, "/comments/"+commentID, nil).Status)
	})

	t.Run("comments of an unpublished post", func(t *testing.T) {
		created := bob.do(http.MethodPost, "/comments", map[string]any{"text": "Hidden soon", "postId": postID})
		require.Equal(t, http.StatusCreated, created.Status, created.Body)

		commentID := created.Body["id"].(string)

		require.Equal(t, http.StatusOK, alice.do(http.MethodPatch, "/posts/"+postID, map[string]any{"published": false}).Status)

		// Only the post's author still reads them, as the post itself
		for name, viewer := range map[string]*client{"anonymous": anonymous, "bob": bob} {
			for _, path := range []string{"/posts/" + postID + "/comments", "/comments?q=hidden"} {
				page := viewer.do(http.MethodGet, path, nil)
				require.Equal(t, http.StatusOK, page.Status, name, path)
				assert.Empty(t, page.Body["data"], name, path)
			}

			count := viewer.do(http.MethodGet, "/comments/count?q=hidden", nil)
			require.Equal(t, http.StatusOK, count.Status, name)
			assert.Equal(t, float64(0), count.Body["count"], name)
			assert.Equal(t, http.StatusNotFound, viewer.do(http.MethodGet, "/comments/"+commentID, nil).Status, name)
		}

		// Its comments too, even to their own author
		own := bob.do(http.MethodGet, "/users/"+bobID+"/comments?q=hidden", nil)
		require.Equal(t, http.StatusOK, own.Status)
		assert.Empty(t, own.Body["data"])
		assert.Len(t, alice.do(http.MethodGet, "/users/"+bobID+"/comments?q=hidden", nil).Body["data"], 1)
		assert.Len(t, alice.do(http.MethodGet, "/posts/"+postID+"/comments", nil).Body["data"], 1)
		assert.Equal(t, http.StatusOK, alice.do(http.MethodGet, "/comments/"+commentID, nil).Status)

		require.Equal(t, http.StatusOK, alice.do(http.MethodPatch, "/posts/"+postID, map[string]any{"published": true}).Status)

		assert.Len(t, anonymous.do(http.MethodGet, "/posts/"+postID+"/comments", nil).Body["data"], 1)
		assert.Equal(t, http.StatusOK, anonymous.do(http.MethodGet, "/comments/"+commentID, nil).Status)

		// Someone else's attempt to unpublish changes nothing, the comments included
		assert.Equal(t, http.StatusForbidden, bob.do(http.MethodPatch, "/posts/"+postID, map[string]any{"published": false}).Status)
		assert.Len(t, anonymous.do(http.MethodGet, "/posts/"+postID+"/comments", nil).Body["data"], 1)

		assert.Equal(t, http.StatusNoContent, bob.do(http.MethodDelete, "/comments/"+commentID, nil).Status)
	})

	t.Run("events", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/posts/events?expand=author", nil)
		require.NoError(t, err)

		stream, err := http.DefaultClient.Do(request)
		require.NoError(t, err)

		defer stream.Body.Close()

		assert.Equal(t, "text/event-stream; charset=utf-8", stream.Header.Get("Content-Type"))

		lines := bufio.NewScanner(stream.Body)
		require.True(t, lines.Scan())
		assert.Equal(t, "retry: 3000", lines.Text())

		published := alice.do(http.MethodPatch, "/posts/"+draftID, map[string]any{"published": true})
		require.Equal(t, http.StatusOK, published.Status, published.Body)

		var event, data string
		for lines.Scan() {
			line := lines.Text()
			if after, ok := strings.CutPrefix(line, "event: "); ok {
				event = after
			}

			if after, ok := strings.CutPrefix(line, "data: "); ok {
				data = after

				break
			}
		}

		assert.Equal(t, "post-added", event)
		assert.Contains(t, data, draftID)
		assert.Contains(t, data, `"name":"Alice A."`)
	})

	t.Run("refresh rotation", func(t *testing.T) {
		u, _ := url.Parse(base)
		stolen := alice.http.Jar.Cookies(u)

		assert.Equal(t, http.StatusOK, alice.do(http.MethodPost, "/auth/refresh", nil).Status)

		thief := newClient(t, base)
		thief.http.Jar.SetCookies(u, stolen)
		assert.Equal(t, http.StatusUnauthorized, thief.do(http.MethodPost, "/auth/refresh", nil).Status)

		// The reuse ended the session: the rightful holder must log in again
		assert.Equal(t, http.StatusUnauthorized, alice.do(http.MethodPost, "/auth/refresh", nil).Status)
		require.Equal(t, http.StatusOK, alice.do(http.MethodPost, "/auth/login", map[string]any{"email": "alice@example.com", "password": "password123"}).Status)
	})

	t.Run("password change revokes other sessions", func(t *testing.T) {
		other := newClient(t, base)
		require.Equal(t, http.StatusOK, other.do(http.MethodPost, "/auth/login", map[string]any{"email": "bob@example.com", "password": "password123"}).Status)

		wrong := bob.do(http.MethodPut, "/me/password", map[string]any{"currentPassword": "nope", "newPassword": "newpassword1", "confirmPassword": "newpassword1"})
		assert.Equal(t, gateway.MsgUpdatePasswordFailed, wrong.Body["message"])

		changed := bob.do(http.MethodPut, "/me/password", map[string]any{"currentPassword": "password123", "newPassword": "newpassword1", "confirmPassword": "newpassword1"})
		require.Equal(t, http.StatusOK, changed.Status, changed.Body)

		assert.Equal(t, http.StatusOK, bob.do(http.MethodGet, "/me", nil).Status)
		assert.Equal(t, http.StatusUnauthorized, other.do(http.MethodGet, "/me", nil).Status)
	})

	t.Run("password reset", func(t *testing.T) {
		assert.Equal(t, http.StatusAccepted, anonymous.do(http.MethodPost, "/auth/forgot-password", map[string]any{"email": "bob@example.com"}).Status)
		assert.Equal(t, http.StatusAccepted, anonymous.do(http.MethodPost, "/auth/forgot-password", map[string]any{"email": "nobody@example.com"}).Status)

		var mail sentMail

		require.Eventually(t, func() bool {
			var ok bool
			mail, ok = box.find("bob@example.com", "reset-password?token=")

			return ok
		}, 5*time.Second, 50*time.Millisecond)

		start := strings.Index(mail.Mail.Text, "http://localhost:8080/reset-password?token=")
		link, err := url.Parse(strings.Fields(mail.Mail.Text[start:])[0])
		require.NoError(t, err)

		token := link.Query().Get("token")

		mismatch := anonymous.do(http.MethodPost, "/auth/reset-password", map[string]any{"token": token, "newPassword": "resetpass1", "confirmPassword": "other"})
		assert.Equal(t, gateway.MsgResetPasswordFailed, mismatch.Body["message"])

		reset := anonymous.do(http.MethodPost, "/auth/reset-password", map[string]any{"token": token, "newPassword": "resetpass1", "confirmPassword": "resetpass1"})
		require.Equal(t, http.StatusNoContent, reset.Status, reset.Body)

		again := anonymous.do(http.MethodPost, "/auth/reset-password", map[string]any{"token": token, "newPassword": "resetpass1", "confirmPassword": "resetpass1"})
		assert.Equal(t, gateway.MsgInvalidResetLink, again.Body["message"])

		assert.Equal(t, http.StatusUnauthorized, bob.do(http.MethodGet, "/me", nil).Status)
		assert.Equal(t, http.StatusOK, bob.do(http.MethodPost, "/auth/login", map[string]any{"email": "bob@example.com", "password": "resetpass1"}).Status)
	})

	t.Run("email change", func(t *testing.T) {
		taken := alice.do(http.MethodPut, "/me/email", map[string]any{"email": "bob@example.com", "currentPassword": "password123"})
		assert.Equal(t, gateway.MsgEmailTaken, taken.Body["message"])

		changed := alice.do(http.MethodPut, "/me/email", map[string]any{"email": "alice@example.org", "currentPassword": "password123"})
		require.Equal(t, http.StatusOK, changed.Status, changed.Body)
		assert.Equal(t, "alice@example.org", changed.Body["email"])
		require.Eventually(t, func() bool { _, ok := box.find("alice@example.com", "Alice"); return ok }, 5*time.Second, 50*time.Millisecond)
	})

	t.Run("rate limits", func(t *testing.T) {
		var last response
		for range 11 {
			last = anonymous.do(http.MethodPost, "/auth/login", map[string]any{"email": "carol@example.com", "password": "wrong-password"})
		}

		assert.Equal(t, http.StatusTooManyRequests, last.Status)
		assert.NotEmpty(t, last.Header.Get("Retry-After"))
	})

	t.Run("http errors", func(t *testing.T) {
		request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, base+"/auth/logout", strings.NewReader("a=b"))
		require.NoError(t, err)

		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		result, err := http.DefaultClient.Do(request)
		require.NoError(t, err)

		_ = result.Body.Close()

		assert.Equal(t, http.StatusForbidden, result.StatusCode)

		missing := anonymous.do(http.MethodGet, "/nope", nil)
		assert.Equal(t, http.StatusNotFound, missing.Status)
		assert.Equal(t, "NOT_FOUND", missing.Body["code"])

		wrongMethod := anonymous.do(http.MethodPut, "/posts", map[string]any{})
		assert.Equal(t, http.StatusMethodNotAllowed, wrongMethod.Status)

		assert.Equal(t, http.StatusBadRequest, anonymous.do(http.MethodGet, "/posts/not-a-uuid", nil).Status)
	})

	t.Run("input limits", func(t *testing.T) {
		long := func(n int) string { return strings.Repeat("a", n) }

		for _, body := range []map[string]any{
			{"title": "", "body": "Empty title", "published": true},
			{"title": long(gateway.MaxTitleLength + 1), "body": "", "published": true},
			{"title": "Long body", "body": long(gateway.MaxBodyLength + 1), "published": true},
		} {
			assert.Equal(t, http.StatusBadRequest, alice.do(http.MethodPost, "/posts", body).Status)
		}

		for _, text := range []string{"", long(gateway.MaxCommentLength + 1)} {
			assert.Equal(t, http.StatusBadRequest, bob.do(http.MethodPost, "/comments", map[string]any{"text": text, "postId": postID}).Status)
		}

		signups := []map[string]any{
			{"name": long(gateway.MaxNameLength + 1), "email": "long-name@example.com", "password": "password123"},
			{"name": "Long password", "email": "long-password@example.com", "password": long(gateway.MaxPasswordBytes + 1)},
			{"name": "Old", "email": "old@example.com", "password": "password123", "age": gateway.MaxAge + 1},
		}
		for _, body := range signups {
			assert.Equal(t, http.StatusBadRequest, anonymous.do(http.MethodPost, "/auth/signup", body).Status, body["email"])
		}

		// 72 bytes, but fewer characters: refused by the gateway's byte count, not by the schema's character count
		multibyte := strings.Repeat("é", gateway.MaxPasswordBytes/2+1)
		refused := anonymous.do(http.MethodPost, "/auth/signup", map[string]any{"name": "Accent", "email": "accent@example.com", "password": multibyte})
		assert.Equal(t, http.StatusBadRequest, refused.Status)
		assert.Equal(t, gateway.MsgPasswordTooLong, refused.Body["message"])
	})

	t.Run("delete post removes its comments", func(t *testing.T) {
		post := alice.do(http.MethodPost, "/posts", map[string]any{"title": "Short lived", "body": "", "published": true})
		require.Equal(t, http.StatusCreated, post.Status, post.Body)
		id := post.Body["id"].(string)

		comment := bob.do(http.MethodPost, "/comments", map[string]any{"text": "Gone soon", "postId": id})
		require.Equal(t, http.StatusCreated, comment.Status, comment.Body)

		assert.Equal(t, http.StatusNoContent, alice.do(http.MethodDelete, "/posts/"+id, nil).Status)
		assert.Equal(t, http.StatusNotFound, bob.do(http.MethodGet, "/comments/"+comment.Body["id"].(string), nil).Status)
	})

	t.Run("delete account", func(t *testing.T) {
		onAlicesPost := bob.do(http.MethodPost, "/comments", map[string]any{"text": "On Alice's post", "postId": postID})
		require.Equal(t, http.StatusCreated, onAlicesPost.Status, onAlicesPost.Body)

		assert.Equal(t, http.StatusNoContent, alice.do(http.MethodDelete, "/me", nil).Status)
		assert.Equal(t, http.StatusUnauthorized, alice.do(http.MethodGet, "/me", nil).Status)
		assert.Equal(t, http.StatusNoContent, alice.do(http.MethodPost, "/auth/logout", nil).Status)

		// Everything Alice wrote went with her account, with the comments that others left on her posts
		assert.Equal(t, http.StatusNotFound, anonymous.do(http.MethodGet, "/posts/"+postID, nil).Status)
		assert.Equal(t, http.StatusNotFound, bob.do(http.MethodGet, "/comments/"+onAlicesPost.Body["id"].(string), nil).Status)
		assert.Equal(t, float64(0), anonymous.do(http.MethodGet, "/posts/count?where="+url.QueryEscape(`{"authorId":{"equals":"`+aliceID+`"}}`), nil).Body["count"])
	})
}

// found are the types and ids of what a search finds, once the index has caught up with want.
func found(t *testing.T, c *client, query string, want ...string) []any {
	t.Helper()

	var (
		page response
		got  []string
	)

	if !assert.Eventually(t, func() bool {
		page = c.do(http.MethodGet, "/search?"+query, nil)
		if page.Status != http.StatusOK {
			return false
		}

		got = got[:0]
		for _, result := range page.Body["data"].([]any) {
			record := result.(map[string]any)
			kind := record["type"].(string)
			got = append(got, kind+":"+record[kind].(map[string]any)["id"].(string))
		}

		return slices.Equal(got, want)
	}, 20*time.Second, 100*time.Millisecond) {
		t.Fatalf("%s found %v (%d %v), want %v", query, got, page.Status, page.Body["message"], want)
	}

	return page.Body["data"].([]any)
}

func TestGatewaySearch(t *testing.T) {
	base, _, store := setup(t, testenv.OpenSearchURL(t))

	// Every client here is 127.0.0.1, and found searches until the index catches up
	limit := gateway.RateLimits[gateway.SearchPerIP]
	gateway.RateLimits[gateway.SearchPerIP] = gateway.RateLimit{Limit: 1 << 20, Window: time.Minute}

	t.Cleanup(func() { gateway.RateLimits[gateway.SearchPerIP] = limit })
	alice := newClient(t, base)
	bob := newClient(t, base)
	anonymous := newClient(t, base)

	aliceID := signup(t, alice, "Alice Liddell", "alice@example.com")
	bobID := signup(t, bob, "Bob Builder", "bob@example.com")

	guide := alice.do(http.MethodPost, "/posts", map[string]any{"title": "Wonderland travel guide", "body": "Rabbit holes, tea parties and croquet.", "published": true})
	require.Equal(t, http.StatusCreated, guide.Status, guide.Body)
	guideID := guide.Body["id"].(string)

	draft := alice.do(http.MethodPost, "/posts", map[string]any{"title": "Unfinished wonderland notes", "body": "", "published": false})
	require.Equal(t, http.StatusCreated, draft.Status, draft.Body)
	draftID := draft.Body["id"].(string)

	comment := bob.do(http.MethodPost, "/comments", map[string]any{"text": "Which wonderland tea party is the best?", "postId": guideID})
	require.Equal(t, http.StatusCreated, comment.Status, comment.Body)
	commentID := comment.Body["id"].(string)

	t.Run("finds posts, comments and users, with their authors and highlights", func(t *testing.T) {
		results := found(t, anonymous, "q=wonderland&type=post,comment&sort=newest", "comment:"+commentID, "post:"+guideID)

		first := results[0].(map[string]any)
		assert.Equal(t, "Bob Builder", first["comment"].(map[string]any)["author"].(map[string]any)["name"])
		assert.Equal(t, "Wonderland travel guide", first["comment"].(map[string]any)["post"].(map[string]any)["title"])
		assert.Contains(t, first["highlights"], map[string]any{"field": "text", "parts": []any{
			map[string]any{"text": "Which ", "match": false},
			map[string]any{"text": "wonderland", "match": true},
			map[string]any{"text": " tea party is the best?", "match": false},
		}})

		second := results[1].(map[string]any)
		assert.Equal(t, "Alice Liddell", second["post"].(map[string]any)["author"].(map[string]any)["name"])

		user := found(t, anonymous, "q=liddel", "user:"+aliceID)[0].(map[string]any)["user"].(map[string]any)
		assert.NotContains(t, user, "email")
		// Emails are not indexed: their domain finds nobody
		found(t, anonymous, "q=example.com&type=user")
	})

	t.Run("finds drafts for their author only", func(t *testing.T) {
		found(t, anonymous, "q=unfinished")
		found(t, bob, "q=unfinished")
		found(t, alice, "q=unfinished", "post:"+draftID)
	})

	t.Run("filters by author and pages", func(t *testing.T) {
		found(t, anonymous, "q=wonderland&author="+bobID, "comment:"+commentID)

		page := anonymous.do(http.MethodGet, "/search?q=wonderland&first=1", nil)
		require.Equal(t, http.StatusOK, page.Status, page.Body)
		assert.InDelta(t, 2, page.Body["totalCount"], 0, "the post and the comment, not the draft")
		info := page.Body["pageInfo"].(map[string]any)
		assert.Equal(t, true, info["hasNextPage"])

		next := anonymous.do(http.MethodGet, "/search?q=wonderland&first=1&after="+url.QueryEscape(info["endCursor"].(string)), nil)
		require.Equal(t, http.StatusOK, next.Status, next.Body)
		assert.Equal(t, true, next.Body["pageInfo"].(map[string]any)["hasPreviousPage"])
		assert.NotEqual(t, page.Body["data"], next.Body["data"])
	})

	t.Run("hides the comments of a post once it is unpublished", func(t *testing.T) {
		unpublished := alice.do(http.MethodPatch, "/posts/"+guideID, map[string]any{"published": false})
		require.Equal(t, http.StatusOK, unpublished.Status, unpublished.Body)

		found(t, anonymous, "q=croquet")
		found(t, bob, "q=party")
		found(t, alice, "q=party&sort=newest", "comment:"+commentID, "post:"+guideID)
	})

	t.Run("refuses what is not a search", func(t *testing.T) {
		for _, query := range []string{"", "q=", "q=" + strings.Repeat("a", gateway.MaxSearchLength+1), "q=go&first=51", "q=go&type=draft", "q=go&author=bob"} {
			refused := anonymous.do(http.MethodGet, "/search?"+query, nil)
			assert.Equal(t, http.StatusBadRequest, refused.Status, query)
		}

		blank := anonymous.do(http.MethodGet, "/search?q=%20%20", nil)
		assert.Equal(t, "BAD_USER_INPUT", blank.Body["code"])

		cursor := anonymous.do(http.MethodGet, "/search?q=go&after=nope", nil)
		assert.Equal(t, "BAD_USER_INPUT", cursor.Body["code"])
		assert.Equal(t, search.MsgInvalidCursor, cursor.Body["message"])
	})

	t.Run("limits searches per client address", func(t *testing.T) {
		store.FlushAll()
		gateway.RateLimits[gateway.SearchPerIP] = gateway.RateLimit{Limit: 1, Window: time.Minute}

		assert.Equal(t, http.StatusOK, anonymous.do(http.MethodGet, "/search?q=go", nil).Status)

		refused := anonymous.do(http.MethodGet, "/search?q=go", nil)
		assert.Equal(t, http.StatusTooManyRequests, refused.Status)
	})
}
