package gateway

import (
	"context"
	"log/slog"
	"time"

	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	commonv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/common/v1"
	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
)

// backfillPageSize is how many comments are looked at in each round of BackfillCommentVisibility.
const backfillPageSize = 100

// BackfillRetry is how long RunCommentVisibilityBackfill waits before trying again when a service does not answer, as
// while the stack starts.
var BackfillRetry = 30 * time.Second

// RunCommentVisibilityBackfill runs BackfillCommentVisibility, and again later if a service fails, until it is done or
// ctx ends. It is meant to run in the background each time the gateway starts.
func (g *Gateway) RunCommentVisibilityBackfill(ctx context.Context) {
	for {
		posts, err := g.BackfillCommentVisibility(ctx)
		if err == nil {
			if posts > 0 {
				g.logger.InfoContext(ctx, "Brought older comments in line with their posts", slog.Int("posts", posts))
			}

			return
		}

		if ctx.Err() != nil {
			return
		}

		g.logger.WarnContext(ctx, "Failed to bring older comments in line with their posts; trying again later", logging.Err(err))

		select {
		case <-ctx.Done():
			return
		case <-time.After(BackfillRetry):
		}
	}
}

// BackfillCommentVisibility brings the comments written before comments carried their post's visibility (the
// migration 00002_add_post_visibility of comments-svc) in line with their posts, and returns how many posts it took.
// Until then each counts as on a published post, so that the comments of a draft would show to everyone, and deleting
// the post's author would leave them behind. The migration cannot do it, as posts and comments live in separate
// databases. Such a comment has no postAuthorId: every comment since gets its post's. After the first time it finds
// nothing to do in one query; every replica may run it at once, as each step can run again.
func (g *Gateway) BackfillCommentVisibility(ctx context.Context) (int, error) {
	done := map[string]bool{}

	for {
		page, err := g.clients.Comments.ListComments(ctx, &commentsv1.ListCommentsRequest{Query: &commonv1.Query{
			Where: whereJSON(Where{"postAuthorId": nil}), PageSize: backfillPageSize,
		}})
		if err != nil {
			return len(done), err
		}

		posts := []string{}

		for _, edge := range page.GetEdges() {
			if post := edge.GetNode().GetPostId(); !done[post] {
				done[post] = true
				posts = append(posts, post)
			}
		}

		if len(posts) == 0 {
			// Comments that a post done already did not take: never expected, and looked at again at the next start
			if len(page.GetEdges()) > 0 {
				ids := make([]string, len(page.GetEdges()))
				for i, edge := range page.GetEdges() {
					ids[i] = edge.GetNode().GetId()
				}

				g.logger.WarnContext(ctx, "Comments stay without their post author", slog.Any("comments", ids))
			}

			return len(done), nil
		}

		for _, post := range posts {
			if err := g.bringCommentsInLine(ctx, post); err != nil {
				return len(done), err
			}
		}
	}
}

// bringCommentsInLine records on every comment of a post whether it is a draft and who wrote it, or deletes them if the
// post is gone.
func (g *Gateway) bringCommentsInLine(ctx context.Context, id string) error {
	found, err := g.clients.Posts.GetPost(ctx, &postsv1.GetPostRequest{Id: id})
	if isNotFound(err) {
		// Left by a post deleted before deleting a post took its comments with it
		_, err = g.clients.Comments.DeleteComments(ctx, &commentsv1.DeleteCommentsRequest{Where: whereJSON(Where{"postId": id})})

		return err
	}

	if err != nil {
		return err
	}

	return g.setCommentsVisibility(ctx, id, !found.GetPost().GetPublished(), found.GetPost().GetAuthorId())
}
