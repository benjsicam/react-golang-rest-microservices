package posts

import (
	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/searchfeed"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/service"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/store"
)

// NewSearchFeed is the SearchFeedService of the posts: what search-svc indexes of them.
func NewSearchFeed(database service.Database) searchv1.SearchFeedServiceServer {
	table := &store.Table[*postsv1.Post]{DB: database.Pool, Model: model(database.Schema), Columns: columns, Scan: scan, ID: (*postsv1.Post).GetId}

	return searchfeed.NewServer(searchfeed.Source[*postsv1.Post]{
		Pool:     database.Pool,
		Schema:   database.Schema,
		Table:    "posts",
		Load:     table.Load,
		ID:       (*postsv1.Post).GetId,
		Document: SearchDocument,
	})
}

// SearchDocument is a post as the search index keeps it: a draft is its author's alone to find.
func SearchDocument(post *postsv1.Post) *searchv1.SearchDocument {
	return &searchv1.SearchDocument{
		Type:       searchv1.RecordType_RECORD_TYPE_POST,
		Id:         post.GetId(),
		AuthorId:   post.GetAuthorId(),
		CreateTime: post.GetCreateTime(),
		Draft:      !post.GetPublished(),
		OwnerId:    post.GetAuthorId(),
		Title:      post.GetTitle(),
		Body:       post.GetBody(),
	}
}
