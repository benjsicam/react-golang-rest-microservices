package gateway

import (
	"context"
	"slices"

	"github.com/danielgtaylor/huma/v2"
	"golang.org/x/sync/errgroup"

	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
	usersv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/users/v1"
)

// maxIDsPerCall is the most ids one call to a microservice looks up: a page of a list is at most MaxPageSize long.
const maxIDsPerCall = MaxPageSize

// PostExpand is a related record a post can embed.
type PostExpand string

// Schema names the PostExpand enum.
func (PostExpand) Schema(registry huma.Registry) *huma.Schema {
	return namedEnum(registry, "PostExpand", "", []any{"author"})
}

// CommentExpand is a related record a comment can embed.
type CommentExpand string

// Schema names the CommentExpand enum.
func (CommentExpand) Schema(registry huma.Registry) *huma.Schema {
	return namedEnum(registry, "CommentExpand", "", []any{"author", "post"})
}

// PostExpandParams is the expand parameter of the endpoints that answer posts.
type PostExpandParams struct {
	Expand []PostExpand `query:"expand,explode" doc:"Related records to embed in each post"`
}

// CommentExpandParams is the expand parameter of the endpoints that answer comments.
type CommentExpandParams struct {
	Expand []CommentExpand `query:"expand,explode" doc:"Related records to embed in each comment"`
}

// findByIDs looks up the records with these ids, each id once, with one batch call per maxIDsPerCall ids. It fails
// with NOT_FOUND, as a lookup of one would, if any of them does not exist.
func findByIDs[T interface{ GetId() string }](ctx context.Context, ids []string, batchGet func(context.Context, []string) ([]T, error)) (map[string]T, error) {
	found, err := lookup(ctx, ids, batchGet)
	if err != nil {
		return nil, err
	}

	for _, id := range ids {
		if _, ok := found[id]; !ok {
			return nil, notFoundError()
		}
	}

	return found, nil
}

// lookup looks up the records with these ids that exist, each id once, with one batch call per maxIDsPerCall ids.
func lookup[T interface{ GetId() string }](ctx context.Context, ids []string, batchGet func(context.Context, []string) ([]T, error)) (map[string]T, error) {
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if !slices.Contains(unique, id) {
			unique = append(unique, id)
		}
	}

	found := make(map[string]T, len(unique))

	for batch := range slices.Chunk(unique, maxIDsPerCall) {
		records, err := batchGet(ctx, batch)
		if err != nil {
			return nil, err
		}

		for _, record := range records {
			found[record.GetId()] = record
		}
	}

	return found, nil
}

// Expander embeds the related records that a request asks for (expand) in the records it answers with. The related
// records of a whole page are looked up together: the authors of a page of 100 posts take one call to the users
// service, not one per post (the N+1 problem). Nothing is kept between calls, so a record is never served stale.
type Expander struct {
	users usersv1.UserServiceClient
	posts postsv1.PostServiceClient
}

func (e *Expander) batchGetUsers(ctx context.Context, ids []string) ([]*usersv1.User, error) {
	response, err := e.users.BatchGetUsers(ctx, &usersv1.BatchGetUsersRequest{Ids: ids})

	return response.GetUsers(), err
}

func (e *Expander) batchGetPosts(ctx context.Context, ids []string) ([]*postsv1.Post, error) {
	response, err := e.posts.BatchGetPosts(ctx, &postsv1.BatchGetPostsRequest{Ids: ids})

	return response.GetPosts(), err
}

func (e *Expander) usersByID(ctx context.Context, ids []string) (map[string]*usersv1.User, error) {
	return findByIDs(ctx, ids, e.batchGetUsers)
}

func (e *Expander) postsByID(ctx context.Context, ids []string) (map[string]*postsv1.Post, error) {
	return findByIDs(ctx, ids, e.batchGetPosts)
}

// Posts are posts as the API answers them, with the related records of expand.
func (e *Expander) Posts(ctx context.Context, records []*postsv1.Post, expand []PostExpand) ([]Post, error) {
	var authors map[string]*usersv1.User

	if slices.Contains(expand, "author") {
		ids := make([]string, len(records))
		for i, record := range records {
			ids[i] = record.GetAuthorId()
		}

		var err error
		if authors, err = e.usersByID(ctx, ids); err != nil {
			return nil, err
		}
	}

	posts := make([]Post, len(records))

	for i, record := range records {
		var author *PublicUser

		if authors != nil {
			user := toPublicUser(authors[record.GetAuthorId()])
			author = &user
		}

		posts[i] = toPost(record, author)
	}

	return posts, nil
}

// Post is a post as the API answers it.
func (e *Expander) Post(ctx context.Context, record *postsv1.Post, expand []PostExpand) (*Post, error) {
	posts, err := e.Posts(ctx, []*postsv1.Post{record}, expand)
	if err != nil {
		return nil, err
	}

	return &posts[0], nil
}

// Comments are comments as the API answers them, with the related records of expand.
func (e *Expander) Comments(ctx context.Context, records []*commentsv1.Comment, expand []CommentExpand) ([]Comment, error) {
	var (
		authors map[string]*usersv1.User
		posts   map[string]*postsv1.Post
	)

	group, groupCtx := errgroup.WithContext(ctx)

	if slices.Contains(expand, "author") {
		ids := make([]string, len(records))
		for i, record := range records {
			ids[i] = record.GetAuthorId()
		}

		group.Go(func() (err error) {
			authors, err = e.usersByID(groupCtx, ids)

			return err
		})
	}

	if slices.Contains(expand, "post") {
		ids := make([]string, len(records))
		for i, record := range records {
			ids[i] = record.GetPostId()
		}

		group.Go(func() (err error) {
			posts, err = e.postsByID(groupCtx, ids)

			return err
		})
	}

	if err := group.Wait(); err != nil {
		return nil, err
	}

	comments := make([]Comment, len(records))

	for i, record := range records {
		var (
			author *PublicUser
			post   *Post
		)

		if authors != nil {
			user := toPublicUser(authors[record.GetAuthorId()])
			author = &user
		}

		// A post unpublished since it was commented on is its author's alone again
		if found, ok := posts[record.GetPostId()]; ok && isVisibleTo(found, requestUser(ctx)) {
			expanded := toPost(found, nil)
			post = &expanded
		}

		comments[i] = toComment(record, author, post)
	}

	return comments, nil
}

// Comment is a comment as the API answers it.
func (e *Expander) Comment(ctx context.Context, record *commentsv1.Comment, expand []CommentExpand) (*Comment, error) {
	comments, err := e.Comments(ctx, []*commentsv1.Comment{record}, expand)
	if err != nil {
		return nil, err
	}

	return &comments[0], nil
}
