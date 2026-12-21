package gateway

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	usersv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/users/v1"
)

type searchFake struct {
	searchv1.SearchServiceClient

	response *searchv1.SearchResponse
}

func (f searchFake) Search(context.Context, *searchv1.SearchRequest, ...grpc.CallOption) (*searchv1.SearchResponse, error) {
	return f.response, nil
}

// The records the services still hold: a hit on any other id was deleted since it was indexed.
type searchPostsFake struct {
	postsv1.PostServiceClient

	posts []*postsv1.Post
}

func (f searchPostsFake) BatchGetPosts(_ context.Context, in *postsv1.BatchGetPostsRequest, _ ...grpc.CallOption) (*postsv1.BatchGetPostsResponse, error) {
	response := &postsv1.BatchGetPostsResponse{}

	for _, post := range f.posts {
		if slices.Contains(in.GetIds(), post.GetId()) {
			response.Posts = append(response.Posts, post)
		}
	}

	return response, nil
}

type searchUsersFake struct{ usersv1.UserServiceClient }

func (searchUsersFake) BatchGetUsers(context.Context, *usersv1.BatchGetUsersRequest, ...grpc.CallOption) (*usersv1.BatchGetUsersResponse, error) {
	return &usersv1.BatchGetUsersResponse{Users: []*usersv1.User{{Id: "author", Name: "Jane"}}}, nil
}

type searchCommentsFake struct {
	commentsv1.CommentServiceClient
}

func (searchCommentsFake) BatchGetComments(context.Context, *commentsv1.BatchGetCommentsRequest, ...grpc.CallOption) (*commentsv1.BatchGetCommentsResponse, error) {
	return &commentsv1.BatchGetCommentsResponse{}, nil
}

// The index can be a moment behind the records: a hit on a record deleted since, or one the viewer may no longer
// see, is left out of the page and of its count.
func TestSearchCountsOnlyTheRecordsItShows(t *testing.T) {
	g, _ := newTestGateway(t)
	posts := searchPostsFake{posts: []*postsv1.Post{
		{Id: "published", AuthorId: "author", Published: true},
		{Id: "draft", AuthorId: "author", Published: false},
	}}
	g.clients.Search = searchFake{response: &searchv1.SearchResponse{TotalSize: 3, Hits: []*searchv1.SearchHit{
		{Type: searchv1.RecordType_RECORD_TYPE_POST, Id: "published", Cursor: "1"},
		{Type: searchv1.RecordType_RECORD_TYPE_POST, Id: "draft", Cursor: "2"},
		{Type: searchv1.RecordType_RECORD_TYPE_POST, Id: "deleted", Cursor: "3"},
	}}}
	g.clients.Comments = searchCommentsFake{}
	g.expander = &Expander{users: searchUsersFake{}, posts: posts}

	cases := []struct {
		name   string
		viewer *usersv1.User
		want   int64
	}{
		{"a visitor", nil, 1},
		{"the author", &usersv1.User{Id: "author"}, 2},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			if c.viewer != nil {
				ctx = context.WithValue(ctx, userKey{}, c.viewer)
			}

			page, err := g.search(ctx, &searchInput{Q: "go", First: 20})
			require.NoError(t, err)
			assert.Len(t, page.Body.Data, int(c.want))
			assert.Equal(t, c.want, page.Body.TotalCount)
			assert.Equal(t, "3", page.Body.PageInfo.EndCursor, "the next page starts after every hit searched")
		})
	}
}
