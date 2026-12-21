package gateway

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
	usersv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/users/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
)

// CreatePostInput is a new post.
type CreatePostInput struct {
	Title     string `json:"title" minLength:"1" maxLength:"200"`
	Body      string `json:"body" maxLength:"20000"`
	Published bool   `json:"published"`
}

// UpdatePostInput is the fields of a post to change.
type UpdatePostInput struct {
	Title     *string `json:"title,omitempty" minLength:"1" maxLength:"200"`
	Body      *string `json:"body,omitempty" maxLength:"20000"`
	Published *bool   `json:"published,omitempty"`
}

// PostsParams are the parameters of the post lists.
type PostsParams struct {
	PageParams
	PostExpandParams

	Where   string `query:"where" doc:"A filter of the posts, as JSON, e.g. {\"published\":{\"equals\":true}}. Combined with q using AND."`
	OrderBy string `query:"orderBy" doc:"The order of the posts, as JSON, e.g. [{\"createdAt\":\"desc\"}]"`
}

type userPostsInput struct {
	IDParam
	PostsParams
}

type postCountInput struct {
	SearchParams

	Where string `query:"where" doc:"A filter of the posts, as JSON, e.g. {\"published\":{\"equals\":true}}. Combined with q using AND."`
}

type postInput struct {
	IDParam
	PostExpandParams
}

type createPostInput struct {
	PostExpandParams

	Body CreatePostInput
}

type updatePostInput struct {
	IDParam
	PostExpandParams

	Body UpdatePostInput
}

type postOutput struct{ Body *Post }

type postsPageOutput struct{ Body PostsPage }

// visibleTo is the filter of the posts someone may read: the published ones, and their own drafts.
func visibleTo(viewer *usersv1.User) Where {
	if viewer == nil {
		return Where{"published": true}
	}

	return Where{"OR": []any{Where{"published": true}, Where{"authorId": viewer.GetId()}}}
}

// isVisibleTo is whether someone may read a post: a draft is its author's alone.
func isVisibleTo(post *postsv1.Post, viewer *usersv1.User) bool {
	return post.GetPublished() || (viewer != nil && post.GetAuthorId() == viewer.GetId())
}

// announce sends a newly published post to the stream of new posts. The post is saved by then, so a failure is
// logged rather than returned: the client would otherwise retry, and create the post twice.
func (g *Gateway) announce(ctx context.Context, post *postsv1.Post) {
	// Even when the client has gone: the post is saved, and a retry would not announce it
	if err := g.bus.Publish(context.WithoutCancel(ctx), TopicPostAdded, post); err != nil {
		g.logger.ErrorContext(ctx, "Failed to announce a new post", logging.Err(err))
	}
}

func (g *Gateway) registerPosts() {
	tags := []string{"posts"}

	register(g, huma.Operation{
		OperationID: "getPosts", Method: http.MethodGet, Path: "/posts", Tags: tags, Security: optionallySignedIn,
		Summary:     "List posts",
		Description: `A page of the published posts, and the drafts of the signed-in user, searched by title with q. Filter with {"published":{"equals":true}} for the published ones only.`,
	}, []int{400, 401}, func(ctx context.Context, input *PostsParams) (*postsPageOutput, error) {
		return g.findPosts(ctx, input, visibleTo(requestUser(ctx)))
	})

	register(g, huma.Operation{
		OperationID: "createPost", Method: http.MethodPost, Path: "/posts", Tags: tags, Security: signedIn, DefaultStatus: http.StatusCreated,
		Summary: "Write a post", Description: "A published post is announced on GET /posts/events.",
	}, []int{400, 401}, g.createPost)

	register(g, huma.Operation{
		OperationID: "getPostCount", Method: http.MethodGet, Path: "/posts/count", Tags: tags, Security: optionallySignedIn,
		Summary: "Count posts", Description: "Counts the published posts, and the drafts of the signed-in user.",
	}, []int{400, 401}, g.getPostCount)

	register(g, huma.Operation{
		OperationID: "streamPosts", Method: http.MethodGet, Path: "/posts/events", Tags: tags,
		Summary:     "Stream new posts",
		Description: "Server-Sent Events: a `post-added` event, whose data is the Post as JSON, each time a post is published (created published, or a draft published). Read it with EventSource.",
		Responses:   eventStreamResponses(TopicPostAdded, "Post"),
	}, []int{400}, g.streamPosts)

	register(g, huma.Operation{
		OperationID: "getPost", Method: http.MethodGet, Path: "/posts/{id}", Tags: tags, Security: optionallySignedIn,
		Summary: "Get a post", Description: "A draft only for its author: anyone else gets 404.",
	}, []int{400, 401, 404}, g.getPost)

	register(g, huma.Operation{
		OperationID: "updatePost", Method: http.MethodPatch, Path: "/posts/{id}", Tags: tags, Security: signedIn,
		Summary: "Edit a post", Description: "Only its author may. A draft that this publishes is announced on GET /posts/events.",
	}, []int{400, 401, 403, 404}, g.updatePost)

	register(g, huma.Operation{
		OperationID: "deletePost", Method: http.MethodDelete, Path: "/posts/{id}", Tags: tags, Security: signedIn, DefaultStatus: http.StatusNoContent,
		Summary: "Delete a post", Description: "Only its author may: the post of another user is answered as not found.",
	}, []int{400, 401, 404}, g.deletePost)

	register(g, huma.Operation{
		OperationID: "getMyPosts", Method: http.MethodGet, Path: "/me/posts", Tags: []string{"posts", "me"}, Security: signedIn,
		Summary: "List the signed-in user's posts", Description: "A page of their posts, drafts included.",
	}, []int{400, 401}, func(ctx context.Context, input *PostsParams) (*postsPageOutput, error) {
		return g.findPosts(ctx, input, Where{"authorId": requestUser(ctx).GetId()})
	})

	register(g, huma.Operation{
		OperationID: "getUserPosts", Method: http.MethodGet, Path: "/users/{id}/posts", Tags: []string{"posts", "users"}, Security: signedIn,
		Summary: "List a user's posts", Description: "A page of the posts the user published, and their drafts too when they are the signed-in user.",
	}, []int{400, 401}, func(ctx context.Context, input *userPostsInput) (*postsPageOutput, error) {
		return g.findPosts(ctx, &input.PostsParams, Where{"AND": []any{Where{"authorId": input.ID}, visibleTo(requestUser(ctx))}})
	})
}

// eventStreamResponses documents a stream of Server-Sent Events.
func eventStreamResponses(event, schema string) map[string]*huma.Response {
	return map[string]*huma.Response{
		"200": {
			Description: "A stream of `" + event + "` events, whose data is a " + schema + " as JSON",
			Content: map[string]*huma.MediaType{
				"text/event-stream": {Schema: &huma.Schema{Type: huma.TypeString, Description: "event: " + event + "\ndata: <" + schema + " as JSON>"}},
			},
		},
	}
}

// findPosts is a page of posts, with the request's search, filter, order and expand, within scope (such as an author).
func (g *Gateway) findPosts(ctx context.Context, input *PostsParams, scope Where) (*postsPageOutput, error) {
	where, err := parseWhere[PostWhereInput](g, input.Where)
	if err != nil {
		return nil, err
	}

	orderBy, err := parseOrderBy[PostOrderByInput](g, input.OrderBy)
	if err != nil {
		return nil, err
	}

	query, err := input.query(and(scope, search("title", input.Q), where), orderBy)
	if err != nil {
		return nil, err
	}

	response, err := g.clients.Posts.ListPosts(ctx, &postsv1.ListPostsRequest{Query: query})
	if err != nil {
		return nil, err
	}

	records := make([]*postsv1.Post, len(response.GetEdges()))
	for i, edge := range response.GetEdges() {
		records[i] = edge.GetNode()
	}

	posts, err := g.expander.Posts(ctx, records, input.Expand)
	if err != nil {
		return nil, err
	}

	return &postsPageOutput{Body: PostsPage{Data: posts, PageInfo: toPageInfo(response.GetPageInfo())}}, nil
}

func (g *Gateway) getPostCount(ctx context.Context, input *postCountInput) (*countOutput, error) {
	where, err := parseWhere[PostWhereInput](g, input.Where)
	if err != nil {
		return nil, err
	}

	response, err := g.clients.Posts.CountPosts(ctx, &postsv1.CountPostsRequest{Where: and(visibleTo(requestUser(ctx)), search("title", input.Q), where)})
	if err != nil {
		return nil, err
	}

	return &countOutput{Body: Count{Count: response.GetCount()}}, nil
}

func (g *Gateway) getPost(ctx context.Context, input *postInput) (*postOutput, error) {
	response, err := g.clients.Posts.GetPost(ctx, &postsv1.GetPostRequest{Id: input.ID})
	if err != nil {
		return nil, err
	}

	if !isVisibleTo(response.GetPost(), requestUser(ctx)) {
		return nil, notFoundError()
	}

	post, err := g.expander.Post(ctx, response.GetPost(), input.Expand)

	return &postOutput{Body: post}, err
}

func (g *Gateway) createPost(ctx context.Context, input *createPostInput) (*postOutput, error) {
	response, err := g.clients.Posts.CreatePost(ctx, &postsv1.CreatePostRequest{
		Title: input.Body.Title, Body: input.Body.Body, Published: input.Body.Published, AuthorId: requestUser(ctx).GetId(),
	})
	if err != nil {
		return nil, err
	}

	// The stream of new posts is open to everyone, so a draft must never reach it
	if response.GetPost().GetPublished() {
		g.announce(ctx, response.GetPost())
	}

	// The post is saved by then: if its related records cannot be read, it is answered without them, not as a failure
	// that the client would retry, creating it twice
	post, err := g.expander.Post(ctx, response.GetPost(), input.Expand)
	if err != nil {
		g.logger.ErrorContext(ctx, "Failed to expand a new post", logging.Err(err))

		plain := toPost(response.GetPost(), nil)
		post = &plain
	}

	return &postOutput{Body: post}, nil
}

func (g *Gateway) updatePost(ctx context.Context, input *updatePostInput) (*postOutput, error) {
	data := &postsv1.Post{Id: input.ID}

	var fields []string

	if input.Body.Title != nil {
		data.Title = *input.Body.Title
		fields = append(fields, "title")
	}

	if input.Body.Body != nil {
		data.Body = *input.Body.Body
		fields = append(fields, "body")
	}

	if input.Body.Published != nil {
		data.Published = *input.Body.Published
		fields = append(fields, "published")
	}

	// A draft that this update publishes is announced then, as createPost announces a post created published
	wasDraft := false

	if data.GetPublished() {
		count, err := g.clients.Posts.CountPosts(ctx, &postsv1.CountPostsRequest{Where: whereJSON(Where{"id": input.ID, "published": false})})
		if err != nil {
			return nil, err
		}

		wasDraft = count.GetCount() > 0
	}

	// A post unpublished takes its comments with it, before it changes: if the comments cannot be hidden, the post
	// stays published. Only for its author, whom UpdatePost lets change it.
	unpublishing := input.Body.Published != nil && !*input.Body.Published
	wasPublished := false

	if unpublishing {
		current, err := g.clients.Posts.GetPost(ctx, &postsv1.GetPostRequest{Id: input.ID})
		if err != nil {
			return nil, err
		}

		if current.GetPost().GetAuthorId() != requestUser(ctx).GetId() {
			unpublishing = false
		} else {
			wasPublished = current.GetPost().GetPublished()
			if err := g.setCommentsVisibility(ctx, input.ID, true, current.GetPost().GetAuthorId()); err != nil {
				// Some may have been hidden by then: shown again, as the post stays published
				if wasPublished {
					g.showCommentsAgain(ctx, input.ID, current.GetPost().GetAuthorId())
				}

				return nil, err
			}
		}
	}

	var record *postsv1.Post

	if len(fields) == 0 {
		// Nothing to change: the post as it is, if its author asks
		response, err := g.clients.Posts.GetPost(ctx, &postsv1.GetPostRequest{Id: input.ID})
		if err != nil {
			return nil, err
		}

		if response.GetPost().GetAuthorId() != requestUser(ctx).GetId() {
			return nil, apiError(CodeForbidden, "You are not allowed to modify this post.")
		}

		record = response.GetPost()
	} else {
		response, err := g.clients.Posts.UpdatePost(ctx, &postsv1.UpdatePostRequest{
			Post: data, UpdateMask: &fieldmaskpb.FieldMask{Paths: fields}, ActorId: requestUser(ctx).GetId(),
		})
		if err != nil {
			// The post stays as it was: so do its comments, if it was published
			if unpublishing && wasPublished {
				g.showCommentsAgain(ctx, input.ID, requestUser(ctx).GetId())
			}

			return nil, err
		}

		record = response.GetPost()
	}

	// Again once the post is a draft: a comment created while it was changing, by someone who found it published, is
	// hidden too (createComment checks once more after it creates one)
	if unpublishing && !record.GetPublished() {
		if err := g.setCommentsVisibility(ctx, record.GetId(), true, record.GetAuthorId()); err != nil {
			return nil, err
		}
	}

	// Announced first, since the announcement is decided by the post having been a draft, which a retry would no
	// longer find
	if wasDraft && record.GetPublished() {
		g.announce(ctx, record)
	}

	// And a post published brings its comments back, once it is. Answered as an error if they stay hidden, so that the
	// client retries (the update is idempotent).
	if input.Body.Published != nil && record.GetPublished() {
		if err := g.setCommentsVisibility(ctx, record.GetId(), false, record.GetAuthorId()); err != nil {
			return nil, err
		}
	}

	// The post is saved by then: if its related records cannot be read, it is answered without them
	post, err := g.expander.Post(ctx, record, input.Expand)
	if err != nil {
		g.logger.ErrorContext(ctx, "Failed to expand an updated post", logging.Err(err))

		plain := toPost(record, nil)
		post = &plain
	}

	return &postOutput{Body: post}, nil
}

// showCommentsAgain shows again the comments of a post that stays published, even when the client has gone (logged if
// that fails).
func (g *Gateway) showCommentsAgain(ctx context.Context, postID, authorID string) {
	if err := g.setCommentsVisibility(context.WithoutCancel(ctx), postID, false, authorID); err != nil {
		g.logger.ErrorContext(ctx, "Failed to show again the comments of a post that stayed published", logging.Err(err), slog.String("postId", postID))
	}
}

// setCommentsVisibility records on the comments of a post whether it is a draft, and its author: the comments of a
// draft are its author's alone to read, as the draft is.
func (g *Gateway) setCommentsVisibility(ctx context.Context, postID string, draft bool, authorID string) error {
	_, err := g.clients.Comments.SetPostVisibility(ctx, &commentsv1.SetPostVisibilityRequest{PostId: postID, PostDraft: draft, PostAuthorId: authorID})

	return err
}

func (g *Gateway) deletePost(ctx context.Context, input *IDParam) (*struct{}, error) {
	response, err := g.clients.Posts.DeletePosts(ctx, &postsv1.DeletePostsRequest{Where: whereJSON(Where{"id": input.ID, "authorId": requestUser(ctx).GetId()})})
	if err != nil {
		return nil, err
	}

	if response.GetCount() == 0 {
		return nil, notFoundError()
	}

	// Its comments go with it, even when the client has gone. The post is gone by then: a failure here is logged, not
	// answered as one that the client would retry and that would then find no post
	where := whereJSON(Where{"postId": input.ID})
	if _, err := g.clients.Comments.DeleteComments(context.WithoutCancel(ctx), &commentsv1.DeleteCommentsRequest{Where: where}); err != nil {
		g.logger.ErrorContext(ctx, "Failed to delete the comments of a deleted post", logging.Err(err), slog.String("postId", input.ID))
	}

	return &struct{}{}, nil
}

func (g *Gateway) streamPosts(ctx context.Context, input *PostExpandParams) (*huma.StreamResponse, error) {
	return g.streams.Stream(ctx, g.bus, TopicPostAdded, func(ctx context.Context, event []byte) (any, error) {
		var record postsv1.Post
		if err := protojson.Unmarshal(event, &record); err != nil {
			return nil, err
		}

		return g.expander.Post(ctx, &record, input.Expand)
	})
}
