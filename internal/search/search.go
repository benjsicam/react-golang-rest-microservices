// Package search is the search microservice: it keeps an OpenSearch index of the blog's posts, comments and users (by
// name: never their email) up to date with the services that own them, and searches it.
//
// The services queue every change to a searchable record in their own database, in the change's transaction (see
// searchfeed); the Indexer reads those queues, indexes each record as it is then, and only then acknowledges the
// changes, so that a change reaches the index even when search-svc, OpenSearch or the network fails on the way. A
// search filters out the drafts, and the comments on them, of everyone but the user searching (see query.body).
package search

import (
	"context"

	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
)

// Name is the service's name.
const Name = "search-svc"

// Server is the SearchService.
type Server struct {
	searchv1.UnimplementedSearchServiceServer

	index *Index
}

// NewServer is the SearchService over an index.
func NewServer(index *Index) *Server { return &Server{index: index} }

// Search is a page of the records a query finds. An index that cannot be searched (OpenSearch down, or the index not
// created yet) is UNAVAILABLE.
func (s *Server) Search(ctx context.Context, request *searchv1.SearchRequest) (*searchv1.SearchResponse, error) {
	q, err := parseQuery(request)
	if err != nil {
		return nil, err
	}

	result, err := s.index.OpenSearch.Search(ctx, s.index.Alias, q.body())
	if err != nil {
		return nil, err
	}

	return q.response(result), nil
}
