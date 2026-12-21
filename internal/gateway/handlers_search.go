package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	usersv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/users/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
)

// SearchType is a kind of record the search finds.
type SearchType string

// The kinds of record the search finds.
const (
	SearchTypePost    SearchType = "post"
	SearchTypeComment SearchType = "comment"
	SearchTypeUser    SearchType = "user"
)

// Schema names the SearchType enum.
func (SearchType) Schema(registry huma.Registry) *huma.Schema {
	return namedEnum(registry, "SearchType", "A kind of record the search finds", []any{"post", "comment", "user"})
}

// SearchSort is the order of search results.
type SearchSort string

// Schema names the SearchSort enum.
func (SearchSort) Schema(registry huma.Registry) *huma.Schema {
	return namedEnum(registry, "SearchSort", "relevance: the best matches first, then the newest; newest: the newest first", []any{"relevance", "newest"})
}

var searchTypes = map[SearchType]searchv1.RecordType{
	SearchTypePost:    searchv1.RecordType_RECORD_TYPE_POST,
	SearchTypeComment: searchv1.RecordType_RECORD_TYPE_COMMENT,
	SearchTypeUser:    searchv1.RecordType_RECORD_TYPE_USER,
}

// HighlightPart is a part of a field's text, which the query matched or not.
type HighlightPart struct {
	Text  string `json:"text"`
	Match bool   `json:"match" doc:"Whether the query matched this part"`
}

// Highlight is the text of a field around what the query matched: a title or name whole, a body or comment cut to
// about 160 characters.
type Highlight struct {
	Field string          `json:"field" enum:"title,body,text,name"`
	Parts []HighlightPart `json:"parts"`
}

// SearchResult is a record the search found, with what of it matched.
type SearchResult struct {
	Type       SearchType  `json:"type"`
	Score      float32     `json:"score" doc:"How well the record matches the query"`
	Cursor     string      `json:"cursor" doc:"The after of the results that follow this one"`
	Highlights []Highlight `json:"highlights"`
	Post       *Post       `json:"post,omitempty" doc:"The post, with its author, when type is post"`
	Comment    *Comment    `json:"comment,omitempty" doc:"The comment, with its author and its post, when type is comment"`
	User       *PublicUser `json:"user,omitempty" doc:"The user, when type is user"`
}

// SearchPage is a page of search results.
type SearchPage struct {
	Data       []SearchResult `json:"data"`
	PageInfo   PageInfo       `json:"pageInfo"`
	TotalCount int64          `json:"totalCount" doc:"How many records the query finds in all"`
}

type searchInput struct {
	Q      string       `query:"q" required:"true" minLength:"1" maxLength:"200" doc:"Words to find, with typos forgiven and the last word completed; \"an exact phrase\", -excluded, either | or, prefix*. 1 to 200 characters."`
	Type   []SearchType `query:"type,explode" doc:"Only records of these types (every type by default)"`
	Author string       `query:"author" format:"uuid" doc:"Only posts and comments by this user"`
	From   time.Time    `query:"from" doc:"Only records created at or after this time"`
	To     time.Time    `query:"to" doc:"Only records created before this time"`
	Sort   SearchSort   `query:"sort" default:"relevance"`
	First  int          `query:"first" minimum:"1" maximum:"50" default:"20" doc:"The page size, between 1 and 50"`
	After  string       `query:"after" doc:"The page after this cursor (a previous page's pageInfo.endCursor)"`
}

type searchPageOutput struct{ Body SearchPage }

func (g *Gateway) registerSearch() {
	register(g, huma.Operation{
		OperationID: "search", Method: http.MethodGet, Path: "/search", Tags: []string{"search"}, Security: optionallySignedIn,
		Summary: "Search posts, comments and users",
		Description: "The most relevant first (or the newest), with the text around each match. Users are found by name. " +
			"Drafts, and the comments on them, are found by their author only. Changes are found within a few seconds.",
	}, []int{400, 401, 429, 503}, g.search)
}

// search is a page of the records a query finds, as the API answers them, in the search's order.
func (g *Gateway) search(ctx context.Context, input *searchInput) (*searchPageOutput, error) {
	if err := g.limiter.Consume(ctx, Hit{SearchPerIP, clientIP(ctx)}); err != nil {
		return nil, err
	}

	viewer := requestUser(ctx)
	request := &searchv1.SearchRequest{
		Query:     input.Q,
		AuthorId:  input.Author,
		Sort:      searchv1.SearchSort_SEARCH_SORT_RELEVANCE,
		PageSize:  int32(input.First),
		PageToken: input.After,
		ViewerId:  viewer.GetId(),
	}

	if input.Sort == "newest" {
		request.Sort = searchv1.SearchSort_SEARCH_SORT_NEWEST
	}

	for _, searchType := range input.Type {
		request.Types = append(request.Types, searchTypes[searchType])
	}

	if !input.From.IsZero() {
		request.From = timestamppb.New(input.From)
	}

	if !input.To.IsZero() {
		request.To = timestamppb.New(input.To)
	}

	response, err := g.clients.Search.Search(ctx, request)
	if code := status.Code(err); code == codes.Unavailable || code == codes.DeadlineExceeded {
		// Only search fails while OpenSearch or search-svc is down: the rest of the API does not need them
		g.logger.WarnContext(ctx, "Search is unavailable", logging.Err(err))

		return nil, apiError(CodeServiceUnavailable, MsgSearchUnavailable)
	}

	if err != nil {
		return nil, err
	}

	results, err := g.searchResults(ctx, response.GetHits(), viewer)
	if err != nil {
		return nil, err
	}

	// The hits left out are not counted either, so that a search whose records fit on one page counts what it shows,
	// and a record the viewer may not see adds nothing to the count.
	left := int64(len(response.GetHits()) - len(results))
	page := SearchPage{Data: results, TotalCount: max(0, response.GetTotalSize()-left), PageInfo: PageInfo{
		HasNextPage:     response.GetNextPageToken() != "",
		HasPreviousPage: input.After != "",
	}}

	if hits := response.GetHits(); len(hits) > 0 {
		page.PageInfo.StartCursor = hits[0].GetCursor()
		page.PageInfo.EndCursor = hits[len(hits)-1].GetCursor()
	}

	return &searchPageOutput{Body: page}, nil
}

// searchResults are the records of hits, read from their services, with their authors (and a comment's post). The
// index lags behind the services by a moment: a record deleted since is left out, and so is one that the viewer may no
// longer read (a post unpublished since).
func (g *Gateway) searchResults(ctx context.Context, hits []*searchv1.SearchHit, viewer *usersv1.User) ([]SearchResult, error) {
	ids := map[searchv1.RecordType][]string{}
	for _, hit := range hits {
		ids[hit.GetType()] = append(ids[hit.GetType()], hit.GetId())
	}

	var (
		posts    map[string]*postsv1.Post
		comments map[string]*commentsv1.Comment
		users    map[string]*usersv1.User
	)

	group, groupCtx := errgroup.WithContext(ctx)

	group.Go(func() (err error) {
		posts, err = lookup(groupCtx, ids[searchv1.RecordType_RECORD_TYPE_POST], g.expander.batchGetPosts)

		return err
	})
	group.Go(func() (err error) {
		comments, err = lookup(groupCtx, ids[searchv1.RecordType_RECORD_TYPE_COMMENT], g.batchGetComments)

		return err
	})

	if err := group.Wait(); err != nil {
		return nil, err
	}

	// The authors of the posts and comments, the users found, and the posts of the comments, in two calls
	userIDs := ids[searchv1.RecordType_RECORD_TYPE_USER]
	postIDs := make([]string, 0, len(comments))

	for _, post := range posts {
		userIDs = append(userIDs, post.GetAuthorId())
	}

	for _, comment := range comments {
		userIDs = append(userIDs, comment.GetAuthorId())
		postIDs = append(postIDs, comment.GetPostId())
	}

	var commented map[string]*postsv1.Post

	group, groupCtx = errgroup.WithContext(ctx)

	group.Go(func() (err error) {
		users, err = lookup(groupCtx, userIDs, g.expander.batchGetUsers)

		return err
	})
	group.Go(func() (err error) {
		commented, err = lookup(groupCtx, postIDs, g.expander.batchGetPosts)

		return err
	})

	if err := group.Wait(); err != nil {
		return nil, err
	}

	author := func(id string) *PublicUser {
		if user, ok := users[id]; ok {
			public := toPublicUser(user)

			return &public
		}

		return nil
	}

	results := make([]SearchResult, 0, len(hits))

	for _, hit := range hits {
		result := SearchResult{Score: hit.GetScore(), Cursor: hit.GetCursor(), Highlights: toHighlights(hit.GetHighlights())}

		switch hit.GetType() {
		case searchv1.RecordType_RECORD_TYPE_POST:
			post, ok := posts[hit.GetId()]
			if !ok || !isVisibleTo(post, viewer) {
				continue
			}

			converted := toPost(post, author(post.GetAuthorId()))
			result.Type, result.Post = SearchTypePost, &converted
		case searchv1.RecordType_RECORD_TYPE_COMMENT:
			comment, ok := comments[hit.GetId()]
			if !ok || !isCommentVisibleTo(comment, viewer) {
				continue
			}

			var post *Post

			if found, ok := commented[comment.GetPostId()]; ok && isVisibleTo(found, viewer) {
				converted := toPost(found, nil)
				post = &converted
			}

			converted := toComment(comment, author(comment.GetAuthorId()), post)
			result.Type, result.Comment = SearchTypeComment, &converted
		case searchv1.RecordType_RECORD_TYPE_USER:
			user := author(hit.GetId())
			if user == nil {
				continue
			}

			result.Type, result.User = SearchTypeUser, user
		default:
			g.logger.WarnContext(ctx, "Search found a record of an unknown type", slog.String("type", hit.GetType().String()))

			continue
		}

		results = append(results, result)
	}

	return results, nil
}

func (g *Gateway) batchGetComments(ctx context.Context, ids []string) ([]*commentsv1.Comment, error) {
	response, err := g.clients.Comments.BatchGetComments(ctx, &commentsv1.BatchGetCommentsRequest{Ids: ids})

	return response.GetComments(), err
}

func toHighlights(highlights []*searchv1.Highlight) []Highlight {
	converted := make([]Highlight, len(highlights))

	for i, highlight := range highlights {
		parts := make([]HighlightPart, len(highlight.GetParts()))
		for j, part := range highlight.GetParts() {
			parts[j] = HighlightPart{Text: part.GetText(), Match: part.GetMatch()}
		}

		converted[i] = Highlight{Field: highlight.GetField(), Parts: parts}
	}

	return converted
}
