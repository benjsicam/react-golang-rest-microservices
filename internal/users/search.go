package users

import (
	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	usersv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/users/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/searchfeed"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/service"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/store"
)

// NewSearchFeed is the SearchFeedService of the users: what search-svc indexes of them.
func NewSearchFeed(database service.Database) searchv1.SearchFeedServiceServer {
	table := &store.Table[*usersv1.User]{DB: database.Pool, Model: model(database.Schema), Columns: columns, Scan: scan, ID: (*usersv1.User).GetId}

	return searchfeed.NewServer(searchfeed.Source[*usersv1.User]{
		Pool:     database.Pool,
		Schema:   database.Schema,
		Table:    "users",
		Load:     table.Load,
		ID:       (*usersv1.User).GetId,
		Document: SearchDocument,
	})
}

// SearchDocument is a user as the search index keeps it: their name, never their email.
func SearchDocument(user *usersv1.User) *searchv1.SearchDocument {
	return &searchv1.SearchDocument{
		Type:       searchv1.RecordType_RECORD_TYPE_USER,
		Id:         user.GetId(),
		CreateTime: user.GetCreateTime(),
		Name:       user.GetName(),
	}
}
