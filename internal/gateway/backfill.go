package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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

// RunCommentVisibilityBackfill runs BackfillCommentVisibility, and again later while posts are left to do, until it is
// done or ctx ends. It is meant to run in the background each time the gateway starts.
func (g *Gateway) RunCommentVisibilityBackfill(ctx context.Context) {
	backfill := g.newCommentVisibilityBackfill()

	for {
		err := backfill.run(ctx)

		if err == nil {
			if len(backfill.done) > 0 {
				g.logger.InfoContext(ctx, "Brought older comments in line with their posts", slog.Int("posts", len(backfill.done)))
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
	backfill := g.newCommentVisibilityBackfill()
	err := backfill.run(ctx)

	return len(backfill.done), err
}

// commentVisibilityBackfill is what the attempts of one backfill share.
type commentVisibilityBackfill struct {
	g *Gateway
	// done holds the posts whose comments are in line with them
	done map[string]bool
	// unsure holds the posts whose comments it wrote, or tried to, without reading the post back after: the write may
	// be undoing a publish or unpublish, and their comments no longer lack their post author, so that the next attempt
	// would not find them by that
	unsure map[string]bool
}

func (g *Gateway) newCommentVisibilityBackfill() *commentVisibilityBackfill {
	return &commentVisibilityBackfill{g: g, done: map[string]bool{}, unsure: map[string]bool{}}
}

// run is one attempt: the posts it left unsure, then every comment without its post author. A post that fails is left
// for the next attempt, so that one whose comments cannot be written does not hold up the others; while a service is
// down or the gateway stops, it stops at once, as every other post would fail the same way.
//
// It goes through those comments by id, each page after the last id of the one before: a cursor would not do, as the
// comments of a page leave the filter once they are brought in line (a cursor whose record is gone gives an empty
// page), and reading the first page again would never get past comments that stay without their post author.
func (b *commentVisibilityBackfill) run(ctx context.Context) error {
	failed := 0

	bring := func(post string) error {
		err := b.bringInLine(ctx, post)
		if err == nil {
			b.done[post] = true

			return nil
		}

		if code := status.Code(err); ctx.Err() != nil || code == codes.Unavailable || code == codes.DeadlineExceeded {
			return err
		}

		b.g.logger.WarnContext(ctx, "Failed to bring the comments of a post in line with it; trying again later", slog.String("post", post), logging.Err(err))

		failed++

		return nil
	}

	for _, post := range slices.Sorted(maps.Keys(b.unsure)) {
		if err := bring(post); err != nil {
			return err
		}
	}

	last := ""

	for {
		where := Where{"postAuthorId": nil}
		if last != "" {
			where["id"] = Where{"gt": last}
		}

		page, err := b.g.clients.Comments.ListComments(ctx, &commentsv1.ListCommentsRequest{Query: &commonv1.Query{
			Where: whereJSON(where), OrderBy: `[{"id":"asc"}]`, PageSize: backfillPageSize,
		}})
		if err != nil {
			return err
		}

		edges := page.GetEdges()
		posts := []string{}

		for _, edge := range edges {
			// A comment on no post (the column allows it, though the gateway never writes one) has no post to follow
			if post := edge.GetNode().GetPostId(); post != "" && !slices.Contains(posts, post) {
				posts = append(posts, post)
			}
		}

		for _, post := range posts {
			if err := bring(post); err != nil {
				return err
			}
		}

		if len(edges) < backfillPageSize {
			break
		}

		last = edges[len(edges)-1].GetNode().GetId()
	}

	if failed > 0 {
		return fmt.Errorf("posts left to bring their comments in line with: %d", failed)
	}

	return nil
}

// commentVisibility is what the comments keep of their post.
type commentVisibility struct {
	draft  bool
	author string
}

// bringInLine records on every comment of a post whether it is a draft and who wrote it, or deletes them if the post
// is gone. It reads the post again after each write, and writes again until what it wrote is what the post still is:
// a publish or unpublish between its read and its write would otherwise be undone by the write, the comments of a
// draft shown to everyone. Each one writes the comments' visibility after changing the post, so that a write of the
// backfill that comes later reads the post as it is. Until that read, the post is unsure.
func (b *commentVisibilityBackfill) bringInLine(ctx context.Context, id string) error {
	var written *commentVisibility

	for {
		found, err := b.g.clients.Posts.GetPost(ctx, &postsv1.GetPostRequest{Id: id})
		if isNotFound(err) {
			// Left by a post deleted before deleting a post took its comments with it
			_, err = b.g.clients.Comments.DeleteComments(ctx, &commentsv1.DeleteCommentsRequest{Where: whereJSON(Where{"postId": id})})
			if err == nil {
				delete(b.unsure, id)
			}

			return err
		}

		if err != nil {
			return err
		}

		visibility := commentVisibility{draft: !found.GetPost().GetPublished(), author: found.GetPost().GetAuthorId()}
		if visibility.author == "" {
			// A post without an author (the column allows it, though the gateway never writes one) leaves no one to
			// record, and the comments service refuses an empty author: its comments stay as they are, shown to everyone
			if visibility.draft {
				b.g.logger.WarnContext(ctx, "A draft without an author: its older comments are left as they are", slog.String("post", id))
			}

			delete(b.unsure, id)

			return nil
		}

		if written != nil && *written == visibility {
			delete(b.unsure, id)

			return nil
		}

		b.unsure[id] = true

		if err := b.g.setCommentsVisibility(ctx, id, visibility.draft, visibility.author); err != nil {
			return err
		}

		written = &visibility
	}
}
