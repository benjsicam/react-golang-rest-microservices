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

// CreateCommentInput is a new comment.
type CreateCommentInput struct {
	Text   string `json:"text" minLength:"1" maxLength:"2000"`
	PostID string `json:"postId" format:"uuid" doc:"The post to comment on"`
}

// UpdateCommentInput is the fields of a comment to change.
type UpdateCommentInput struct {
	Text *string `json:"text,omitempty" minLength:"1" maxLength:"2000"`
}

// CommentsParams are the parameters of the comment lists.
type CommentsParams struct {
	PageParams
	CommentExpandParams

	Where   string `query:"where" doc:"A filter of the comments, as JSON, e.g. {\"text\":{\"contains\":\"thanks\"}}. Combined with q using AND."`
	OrderBy string `query:"orderBy" doc:"The order of the comments, as JSON, e.g. [{\"createdAt\":\"asc\"}]"`
}

type scopedCommentsInput struct {
	IDParam
	CommentsParams
}

type commentCountInput struct {
	SearchParams

	Where string `query:"where" doc:"A filter of the comments, as JSON, e.g. {\"text\":{\"contains\":\"thanks\"}}. Combined with q using AND."`
}

type commentInput struct {
	IDParam
	CommentExpandParams
}

type postEventsInput struct {
	IDParam
	CommentExpandParams
}

type createCommentInput struct {
	CommentExpandParams

	Body CreateCommentInput
}

type updateCommentInput struct {
	IDParam
	CommentExpandParams

	Body UpdateCommentInput
}

type commentOutput struct{ Body *Comment }

type commentsPageOutput struct{ Body CommentsPage }

func (g *Gateway) registerComments() {
	tags := []string{"comments"}

	register(g, huma.Operation{
		OperationID: "getComments", Method: http.MethodGet, Path: "/comments", Tags: tags, Security: optionallySignedIn,
		Summary: "List comments", Description: "A page of comments, searched by text with q.",
	}, []int{400, 401}, func(ctx context.Context, input *CommentsParams) (*commentsPageOutput, error) {
		return g.findComments(ctx, input, nil)
	})

	register(g, huma.Operation{
		OperationID: "createComment", Method: http.MethodPost, Path: "/comments", Tags: tags, Security: signedIn, DefaultStatus: http.StatusCreated,
		Summary: "Comment on a post", Description: "Announced on the post's GET /posts/{id}/comments/events.",
	}, []int{400, 401}, g.createComment)

	register(g, huma.Operation{
		OperationID: "getCommentCount", Method: http.MethodGet, Path: "/comments/count", Tags: tags, Security: optionallySignedIn,
		Summary: "Count comments",
	}, []int{400, 401}, g.getCommentCount)

	register(g, huma.Operation{
		OperationID: "getComment", Method: http.MethodGet, Path: "/comments/{id}", Tags: tags, Security: optionallySignedIn,
		Summary: "Get a comment",
	}, []int{400, 401, 404}, g.getComment)

	register(g, huma.Operation{
		OperationID: "updateComment", Method: http.MethodPatch, Path: "/comments/{id}", Tags: tags, Security: signedIn,
		Summary: "Edit a comment", Description: "Only its author may.",
	}, []int{400, 401, 403, 404}, g.updateComment)

	register(g, huma.Operation{
		OperationID: "deleteComment", Method: http.MethodDelete, Path: "/comments/{id}", Tags: tags, Security: signedIn, DefaultStatus: http.StatusNoContent,
		Summary: "Delete a comment", Description: "Only its author may: the comment of another user is answered as not found.",
	}, []int{400, 401, 404}, g.deleteComment)

	register(g, huma.Operation{
		OperationID: "getPostComments", Method: http.MethodGet, Path: "/posts/{id}/comments", Tags: []string{"comments", "posts"}, Security: optionallySignedIn,
		Summary: "List a post's comments",
	}, []int{400, 401}, func(ctx context.Context, input *scopedCommentsInput) (*commentsPageOutput, error) {
		return g.findComments(ctx, &input.CommentsParams, Where{"postId": input.ID})
	})

	register(g, huma.Operation{
		OperationID: "streamPostComments", Method: http.MethodGet, Path: "/posts/{id}/comments/events", Tags: []string{"comments", "posts"},
		Summary:     "Stream a post's new comments",
		Description: "Server-Sent Events: a `comment-added` event, whose data is the Comment as JSON, each time someone comments on the post. Read it with EventSource. The stream is public, so it leaves out comments on a draft, which only the post's author can read through the other endpoints.",
		Responses:   eventStreamResponses(TopicCommentAdded, "Comment"),
	}, []int{400}, g.streamPostComments)

	register(g, huma.Operation{
		OperationID: "getUserComments", Method: http.MethodGet, Path: "/users/{id}/comments", Tags: []string{"comments", "users"}, Security: signedIn,
		Summary: "List a user's comments",
	}, []int{400, 401}, func(ctx context.Context, input *scopedCommentsInput) (*commentsPageOutput, error) {
		return g.findComments(ctx, &input.CommentsParams, Where{"authorId": input.ID})
	})
}

// commentsVisibleTo is the filter of the comments someone may read: those of published posts, and those of their own
// drafts.
func commentsVisibleTo(viewer *usersv1.User) Where {
	if viewer == nil {
		return Where{"postDraft": false}
	}

	return Where{"OR": []any{Where{"postDraft": false}, Where{"postAuthorId": viewer.GetId()}}}
}

// isCommentVisibleTo is whether someone may read a comment: one on a draft is the draft's author's alone.
func isCommentVisibleTo(comment *commentsv1.Comment, viewer *usersv1.User) bool {
	return !comment.GetPostDraft() || (viewer != nil && comment.GetPostAuthorId() == viewer.GetId())
}

// recheckCommentVisibility brings a new comment in line with its post, which may have changed between createComment's
// look at it and the comment's creation: a post unpublished meanwhile hid its comments before this one existed, and a
// draft published meanwhile showed them. A comment whose post can no longer be read (deleted, or the posts service
// failing) is taken back, and so is one that cannot be hidden on a draft, and an error is returned, for the client to
// retry.
func (g *Gateway) recheckCommentVisibility(ctx context.Context, comment *commentsv1.Comment) error {
	post, err := g.clients.Posts.GetPost(ctx, &postsv1.GetPostRequest{Id: comment.GetPostId()})
	if err != nil {
		g.takeBack(ctx, comment)

		if isNotFound(err) {
			return userInputError(MsgPostNotFound)
		}

		return err
	}

	draft := !post.GetPost().GetPublished()
	if comment.GetPostDraft() == draft {
		return nil
	}

	if err := g.setCommentsVisibility(ctx, comment.GetPostId(), draft, post.GetPost().GetAuthorId()); err != nil {
		// Left hidden on a post published meanwhile, the comment is its post author's alone until the post changes
		// again: logged. Left visible on a draft, it would show the draft to others.
		if !draft {
			g.logger.ErrorContext(ctx, "Failed to show a new comment on a post published meanwhile", logging.Err(err), slog.String("commentId", comment.GetId()))

			return nil
		}

		g.takeBack(ctx, comment)

		return err
	}

	comment.PostDraft = draft

	return nil
}

// takeBack deletes a new comment that must not stay, even when the client has gone (logged if that fails too).
func (g *Gateway) takeBack(ctx context.Context, comment *commentsv1.Comment) {
	where := whereJSON(Where{"id": comment.GetId()})
	if _, err := g.clients.Comments.DeleteComments(context.WithoutCancel(ctx), &commentsv1.DeleteCommentsRequest{Where: where}); err != nil {
		g.logger.ErrorContext(ctx, "Failed to take back a new comment", logging.Err(err), slog.String("commentId", comment.GetId()))
	}
}

// findComments is a page of comments, with the request's search, filter, order and expand, within scope (such as a
// post).
func (g *Gateway) findComments(ctx context.Context, input *CommentsParams, scope Where) (*commentsPageOutput, error) {
	where, err := parseWhere[CommentWhereInput](g, input.Where)
	if err != nil {
		return nil, err
	}

	orderBy, err := parseOrderBy[CommentOrderByInput](g, input.OrderBy)
	if err != nil {
		return nil, err
	}

	query, err := input.query(and(scope, commentsVisibleTo(requestUser(ctx)), search("text", input.Q), where), orderBy)
	if err != nil {
		return nil, err
	}

	response, err := g.clients.Comments.ListComments(ctx, &commentsv1.ListCommentsRequest{Query: query})
	if err != nil {
		return nil, err
	}

	records := make([]*commentsv1.Comment, len(response.GetEdges()))
	for i, edge := range response.GetEdges() {
		records[i] = edge.GetNode()
	}

	comments, err := g.expander.Comments(ctx, records, input.Expand)
	if err != nil {
		return nil, err
	}

	return &commentsPageOutput{Body: CommentsPage{Data: comments, PageInfo: toPageInfo(response.GetPageInfo())}}, nil
}

func (g *Gateway) getCommentCount(ctx context.Context, input *commentCountInput) (*countOutput, error) {
	where, err := parseWhere[CommentWhereInput](g, input.Where)
	if err != nil {
		return nil, err
	}

	response, err := g.clients.Comments.CountComments(ctx, &commentsv1.CountCommentsRequest{Where: and(commentsVisibleTo(requestUser(ctx)), search("text", input.Q), where)})
	if err != nil {
		return nil, err
	}

	return &countOutput{Body: Count{Count: response.GetCount()}}, nil
}

func (g *Gateway) getComment(ctx context.Context, input *commentInput) (*commentOutput, error) {
	response, err := g.clients.Comments.GetComment(ctx, &commentsv1.GetCommentRequest{Id: input.ID})
	if err != nil {
		return nil, err
	}

	if !isCommentVisibleTo(response.GetComment(), requestUser(ctx)) {
		return nil, notFoundError()
	}

	comment, err := g.expander.Comment(ctx, response.GetComment(), input.Expand)

	return &commentOutput{Body: comment}, err
}

func (g *Gateway) createComment(ctx context.Context, input *createCommentInput) (*commentOutput, error) {
	// Only on a post the user can see: a draft is its author's alone, and its comments would show it with expand=post
	post, err := g.clients.Posts.GetPost(ctx, &postsv1.GetPostRequest{Id: input.Body.PostID})
	if isNotFound(err) || (err == nil && !isVisibleTo(post.GetPost(), requestUser(ctx))) {
		return nil, userInputError(MsgPostNotFound)
	}

	if err != nil {
		return nil, err
	}

	response, err := g.clients.Comments.CreateComment(ctx, &commentsv1.CreateCommentRequest{
		Text: input.Body.Text, PostId: input.Body.PostID, AuthorId: requestUser(ctx).GetId(),
		PostDraft: !post.GetPost().GetPublished(), PostAuthorId: post.GetPost().GetAuthorId(),
	})
	if err != nil {
		return nil, err
	}

	// The post may have been unpublished, or published, meanwhile: its comments were hidden or shown before this one
	// existed
	if err := g.recheckCommentVisibility(ctx, response.GetComment()); err != nil {
		return nil, err
	}

	// The comment is saved by then: a failure to announce it is logged, so that a retry does not post it twice
	if err := g.bus.Publish(ctx, TopicCommentAdded, response.GetComment()); err != nil {
		g.logger.ErrorContext(ctx, "Failed to announce a new comment", logging.Err(err))
	}

	// The comment is saved by then: if its related records cannot be read, it is answered without them, not as a
	// failure that the client would retry, posting it twice
	comment, err := g.expander.Comment(ctx, response.GetComment(), input.Expand)
	if err != nil {
		g.logger.ErrorContext(ctx, "Failed to expand a new comment", logging.Err(err))

		plain := toComment(response.GetComment(), nil, nil)
		comment = &plain
	}

	return &commentOutput{Body: comment}, nil
}

func (g *Gateway) updateComment(ctx context.Context, input *updateCommentInput) (*commentOutput, error) {
	var record *commentsv1.Comment

	if input.Body.Text == nil {
		// Nothing to change: the comment as it is, if its author asks
		response, err := g.clients.Comments.GetComment(ctx, &commentsv1.GetCommentRequest{Id: input.ID})
		if err != nil {
			return nil, err
		}

		if response.GetComment().GetAuthorId() != requestUser(ctx).GetId() {
			return nil, apiError(CodeForbidden, "You are not allowed to modify this comment.")
		}

		record = response.GetComment()
	} else {
		response, err := g.clients.Comments.UpdateComment(ctx, &commentsv1.UpdateCommentRequest{
			Comment:    &commentsv1.Comment{Id: input.ID, Text: *input.Body.Text},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"text"}},
			ActorId:    requestUser(ctx).GetId(),
		})
		if err != nil {
			return nil, err
		}

		record = response.GetComment()
	}

	comment, err := g.expander.Comment(ctx, record, input.Expand)

	return &commentOutput{Body: comment}, err
}

func (g *Gateway) deleteComment(ctx context.Context, input *IDParam) (*struct{}, error) {
	response, err := g.clients.Comments.DeleteComments(ctx, &commentsv1.DeleteCommentsRequest{Where: whereJSON(Where{"id": input.ID, "authorId": requestUser(ctx).GetId()})})
	if err != nil {
		return nil, err
	}

	if response.GetCount() == 0 {
		return nil, notFoundError()
	}

	return &struct{}{}, nil
}

func (g *Gateway) streamPostComments(ctx context.Context, input *postEventsInput) (*huma.StreamResponse, error) {
	return g.streams.Stream(ctx, g.bus, TopicCommentAdded, func(ctx context.Context, event []byte) (any, error) {
		var record commentsv1.Comment
		if err := protojson.Unmarshal(event, &record); err != nil {
			return nil, err
		}

		// The stream is open to everyone: a comment on a draft is its author's alone
		if record.GetPostId() != input.ID || record.GetPostDraft() {
			return nil, nil
		}

		return g.expander.Comment(ctx, &record, input.Expand)
	})
}
