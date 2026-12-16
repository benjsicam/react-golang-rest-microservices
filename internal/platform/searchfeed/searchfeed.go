// Package searchfeed is what a service whose records are searchable (posts, comments, users) offers search-svc: the
// changes to its records that the search index has yet to take, each with its record as it is now, and a reindex.
//
// A trigger on the service's table queues the id of every record that changes in search_outbox, in the change's own
// transaction (see the services' migrations): a change that commits is queued, and one that rolls back is not, so the
// index misses nothing even when search-svc, OpenSearch or the network fails. search-svc reads the queue in order,
// indexes the records, and only then takes their changes off it, so a change is indexed at least once.
package searchfeed

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/postgres"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/rpcerr"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/telemetry"
)

// The page sizes of ListSearchChanges.
const (
	DefaultPageSize = 100
	MaxPageSize     = 1000
)

// Source is a table whose records are searchable.
type Source[T any] struct {
	Pool   *pgxpool.Pool
	Schema string
	// Table is the table's name, in Schema.
	Table string
	// Load reads the records of these ids that exist, from the database: never from a cache, which may lag behind it.
	Load func(ctx context.Context, ids []string) ([]T, error)
	// ID is a record's id.
	ID func(T) string
	// Document is a record as the index keeps it.
	Document func(T) *searchv1.SearchDocument
}

// Server is the SearchFeedService of a source.
type Server[T any] struct {
	searchv1.UnimplementedSearchFeedServiceServer

	source Source[T]
}

// NewServer is the SearchFeedService of a source.
func NewServer[T any](source Source[T]) *Server[T] { return &Server[T]{source: source} }

func (s *Server[T]) outbox() string { return postgres.Table(s.source.Schema, "search_outbox") }

// ListSearchChanges are the oldest changes not yet acknowledged, each with its record as it is now. The record is read
// after its change, so it is never older than the change: a change that a later one overtook is indexed with the
// later record, which the later change then indexes again.
func (s *Server[T]) ListSearchChanges(ctx context.Context, request *searchv1.ListSearchChangesRequest) (*searchv1.ListSearchChangesResponse, error) {
	// search-svc reads the feed every second or so: its queries are not traced (see grpcserver.Traced)
	ctx = telemetry.Untraced(ctx)
	size := request.GetPageSize()

	switch {
	case size < 0 || size > MaxPageSize:
		return nil, rpcerr.InvalidArgument("The page size must be between 1 and 1000.")
	case size == 0:
		size = DefaultPageSize
	}

	rows, err := s.source.Pool.Query(ctx, "SELECT seq, record::text FROM "+s.outbox()+" ORDER BY seq LIMIT $1", size)
	if err != nil {
		return nil, err
	}

	changes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*searchv1.SearchChange, error) {
		change := &searchv1.SearchChange{}

		return change, row.Scan(&change.Sequence, &change.Id)
	})
	if err != nil || len(changes) == 0 {
		return &searchv1.ListSearchChangesResponse{Changes: changes}, err
	}

	ids := make([]string, len(changes))
	for i, change := range changes {
		ids[i] = change.GetId()
	}

	records, err := s.source.Load(ctx, ids)
	if err != nil {
		return nil, err
	}

	documents := make(map[string]*searchv1.SearchDocument, len(records))
	for _, record := range records {
		documents[s.source.ID(record)] = s.source.Document(record)
	}

	for _, change := range changes {
		change.Document = documents[change.GetId()]
	}

	return &searchv1.ListSearchChangesResponse{Changes: changes}, nil
}

// AckSearchChanges takes the changes of these sequences off the queue. They are named one by one, not "up to" the
// last one: a transaction that took an earlier sequence but committed later is still to be indexed.
func (s *Server[T]) AckSearchChanges(ctx context.Context, request *searchv1.AckSearchChangesRequest) (*searchv1.AckSearchChangesResponse, error) {
	if len(request.GetSequences()) > MaxPageSize {
		return nil, rpcerr.InvalidArgument("Too many sequences.")
	}

	if len(request.GetSequences()) > 0 {
		if _, err := s.source.Pool.Exec(ctx, "DELETE FROM "+s.outbox()+" WHERE seq = ANY($1::bigint[])", request.GetSequences()); err != nil {
			return nil, err
		}
	}

	return &searchv1.AckSearchChangesResponse{}, nil
}

// QueueSearchReindex queues a change for every record, in one statement, so that a new index gets every record that
// exists, and every change made since through the trigger.
func (s *Server[T]) QueueSearchReindex(ctx context.Context, _ *searchv1.QueueSearchReindexRequest) (*searchv1.QueueSearchReindexResponse, error) {
	var last int64

	err := s.source.Pool.QueryRow(ctx, "WITH queued AS (INSERT INTO "+s.outbox()+" (record) SELECT id FROM "+
		postgres.Table(s.source.Schema, s.source.Table)+" ORDER BY created_at RETURNING seq) SELECT coalesce(max(seq), 0) FROM queued").Scan(&last)
	if err != nil {
		return nil, err
	}

	return &searchv1.QueueSearchReindexResponse{LastSequence: last}, nil
}
