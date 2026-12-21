package comments

import (
	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/searchfeed"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/service"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/store"
)

// NewSearchFeed is the SearchFeedService of the comments: what search-svc indexes of them.
func NewSearchFeed(database service.Database) searchv1.SearchFeedServiceServer {
	table := &store.Table[*commentsv1.Comment]{DB: database.Pool, Model: model(database.Schema), Columns: columns, Scan: scan, ID: (*commentsv1.Comment).GetId}

	return searchfeed.NewServer(searchfeed.Source[*commentsv1.Comment]{
		Pool:     database.Pool,
		Schema:   database.Schema,
		Table:    "comments",
		Load:     table.Load,
		ID:       (*commentsv1.Comment).GetId,
		Document: SearchDocument,
	})
}

// SearchDocument is a comment as the search index keeps it: the comments of a draft are the post's author's alone to
// find, as the draft is.
func SearchDocument(comment *commentsv1.Comment) *searchv1.SearchDocument {
	return &searchv1.SearchDocument{
		Type:       searchv1.RecordType_RECORD_TYPE_COMMENT,
		Id:         comment.GetId(),
		AuthorId:   comment.GetAuthorId(),
		PostId:     comment.GetPostId(),
		CreateTime: comment.GetCreateTime(),
		Draft:      comment.GetPostDraft(),
		OwnerId:    comment.GetPostAuthorId(),
		Text:       comment.GetText(),
	}
}
