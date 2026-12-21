package search

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"

	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
)

// The pace of the indexer: a feed is read every PollInterval while it is idle, at once again while it has a backlog,
// and after a growing pause, up to maxBackoff, while it or OpenSearch fails.
const (
	DefaultPollInterval = time.Second
	batchSize           = 500
	maxBackoff          = 30 * time.Second
)

// Feed is the search feed of a service whose records are searchable.
type Feed struct {
	// Type is the type of its records.
	Type   searchv1.RecordType
	Client searchv1.SearchFeedServiceClient
}

// Indexer keeps the index up to date with the services' records: it reads each service's feed in order, indexes the
// records that changed, and acknowledges the changes it indexed, so that the feed keeps any it did not.
type Indexer struct {
	index    *Index
	feeds    []Feed
	logger   *slog.Logger
	interval time.Duration
	tracer   trace.Tracer

	// preparing lets one feed at a time prepare the index again
	preparing sync.Mutex

	mu sync.Mutex
	// filling are, while a new version of the index fills, the last change that the fill queued in each feed whose
	// feed has not passed it yet.
	filling map[searchv1.RecordType]int64
}

// NewIndexer is the indexer of the index, from these feeds, which reads an idle feed every interval.
func NewIndexer(index *Index, feeds []Feed, logger *slog.Logger, interval time.Duration) *Indexer {
	if interval <= 0 {
		interval = DefaultPollInterval
	}

	return &Indexer{index: index, feeds: feeds, logger: logger, interval: interval, tracer: otel.Tracer("search-svc/indexer")}
}

// Run indexes until ctx ends. It prepares the index first, retrying until OpenSearch and the feeds answer.
func (x *Indexer) Run(ctx context.Context) error {
	for backoff := x.interval; ; backoff = min(backoff*2, maxBackoff) {
		err := x.prepare(ctx)
		if err == nil {
			break
		}

		x.logger.WarnContext(ctx, "Failed to prepare the search index; retrying", logging.Err(err), slog.Duration("retryIn", backoff))

		if !sleep(ctx, backoff) {
			return nil
		}
	}

	group, ctx := errgroup.WithContext(ctx)

	for _, feed := range x.feeds {
		group.Go(func() error {
			x.follow(ctx, feed)

			return nil
		})
	}

	return group.Wait()
}

// prepare prepares the index (see Index.Prepare) and, when its version is to be filled, queues every record of every
// feed again. A fill that a restart interrupted starts over: indexing a record twice changes nothing.
func (x *Indexer) prepare(ctx context.Context) error {
	x.preparing.Lock()
	defer x.preparing.Unlock()

	ctx, span := x.tracer.Start(ctx, "prepare "+x.index.Name)
	defer span.End()

	fill, err := x.index.Prepare(ctx)
	if err != nil || !fill {
		return recordError(span, err)
	}

	filling := make(map[searchv1.RecordType]int64, len(x.feeds))

	for _, feed := range x.feeds {
		response, err := feed.Client.QueueSearchReindex(ctx, &searchv1.QueueSearchReindexRequest{})
		if err != nil {
			return recordError(span, err)
		}

		filling[feed.Type] = response.GetLastSequence()
	}

	x.mu.Lock()
	x.filling = filling
	x.mu.Unlock()

	x.logger.InfoContext(ctx, "Filling the search index with every record", slog.String("index", x.index.Name))

	return nil
}

// follow indexes a feed's changes until ctx ends.
func (x *Indexer) follow(ctx context.Context, feed Feed) {
	backoff := x.interval

	for ctx.Err() == nil {
		count, err := x.step(ctx, feed)

		switch {
		case err != nil && ctx.Err() == nil:
			x.logger.WarnContext(ctx, "Failed to index changes; retrying", slog.String("feed", typeName(feed.Type)), logging.Err(err), slog.Duration("retryIn", backoff))

			// The index is gone (deleted by hand, a cluster restored empty): it is created and filled again
			if isStatus(err, 404) {
				if err := x.prepare(ctx); err != nil {
					x.logger.WarnContext(ctx, "Failed to prepare the search index", logging.Err(err))
				}
			}

			sleep(ctx, backoff)
			backoff = min(backoff*2, maxBackoff)

			continue
		case count == batchSize:
			// A backlog: the next batch at once
		default:
			sleep(ctx, x.interval)
		}

		backoff = x.interval
	}
}

// step indexes a batch of a feed's changes, and returns how many it read.
func (x *Indexer) step(ctx context.Context, feed Feed) (int, error) {
	response, err := feed.Client.ListSearchChanges(ctx, &searchv1.ListSearchChangesRequest{PageSize: batchSize})
	if err != nil {
		return 0, err
	}

	changes := response.GetChanges()
	if len(changes) == 0 {
		x.passed(ctx, feed.Type, 0)

		return 0, nil
	}

	name := typeName(feed.Type)

	ctx, span := x.tracer.Start(ctx, "index "+name, trace.WithAttributes(attribute.Int("app.search.changes", len(changes))))
	defer span.End()

	// One action per record, at its latest change: the record is the same in each of its changes, as it is now
	latest := map[string]*searchv1.SearchChange{}
	order := make([]string, 0, len(changes))

	for _, change := range changes {
		previous, seen := latest[change.GetId()]
		if !seen {
			order = append(order, change.GetId())
		}

		if !seen || change.GetSequence() > previous.GetSequence() {
			latest[change.GetId()] = change
		}
	}

	actions := make([]bulkAction, len(order))

	for i, id := range order {
		change := latest[id]
		actions[i] = bulkAction{ID: documentID(feed.Type, id), Version: change.GetSequence()}

		if change.GetDocument() != nil {
			actions[i].Document = toDocument(change.GetDocument())
		}
	}

	failed, failures, err := x.index.OpenSearch.Bulk(ctx, x.index.WriteAlias, actions)
	if err != nil {
		return 0, recordError(span, err)
	}

	if len(failed) > 0 {
		// They stay in the feed, and are retried with the next batches
		span.SetStatus(codes.Error, "some records were not indexed")
		x.logger.ErrorContext(ctx, "Some records were not indexed", slog.String("feed", name), slog.Int("count", len(failed)), slog.Any("errors", failures), slog.Any("ids", failed))
	}

	acked := make([]int64, 0, len(changes))

	for _, change := range changes {
		if !slices.Contains(failed, documentID(feed.Type, change.GetId())) {
			acked = append(acked, change.GetSequence())
		}
	}

	if _, err := feed.Client.AckSearchChanges(ctx, &searchv1.AckSearchChangesRequest{Sequences: acked}); err != nil {
		// The changes are indexed again with the next batch, which changes nothing
		return 0, recordError(span, err)
	}

	if len(acked) == len(changes) {
		x.passed(ctx, feed.Type, changes[0].GetSequence())
	}

	return len(changes), nil
}

// passed records that a feed's oldest pending change is now lowest (0 for none), and promotes the index once every
// feed is past the changes its fill queued.
func (x *Indexer) passed(ctx context.Context, feed searchv1.RecordType, lowest int64) {
	x.mu.Lock()
	defer x.mu.Unlock()

	last, filling := x.filling[feed]
	if !filling || (lowest != 0 && lowest <= last) {
		return
	}

	delete(x.filling, feed)

	if len(x.filling) > 0 {
		return
	}

	if err := x.index.Promote(ctx); err != nil {
		// Tried again when a feed is next read
		x.filling[feed] = last
		x.logger.WarnContext(ctx, "Failed to swap to the new search index", logging.Err(err))
	}
}

// documentID is the id of a record's document: ids are unique per type only.
func documentID(recordType searchv1.RecordType, id string) string {
	return typeName(recordType) + ":" + id
}

// highlightMarks are the characters that wrap a match in a highlight (see highlightPreTag): taken out of what is
// indexed, so that a record's own text cannot fake one.
var highlightMarks = strings.NewReplacer(highlightPreTag, " ", highlightPostTag, " ")

// document is a record as the index keeps it (see index.json).
type document struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Key       string `json:"key"`
	Author    string `json:"author,omitempty"`
	Post      string `json:"post,omitempty"`
	Owner     string `json:"owner,omitempty"`
	Draft     bool   `json:"draft"`
	CreatedAt string `json:"createdAt"`
	Title     string `json:"title,omitempty"`
	Body      string `json:"body,omitempty"`
	Text      string `json:"text,omitempty"`
	Name      string `json:"name,omitempty"`
}

func toDocument(source *searchv1.SearchDocument) document {
	return document{
		Type:      typeName(source.GetType()),
		ID:        source.GetId(),
		Key:       documentID(source.GetType(), source.GetId()),
		Author:    source.GetAuthorId(),
		Post:      source.GetPostId(),
		Owner:     source.GetOwnerId(),
		Draft:     source.GetDraft(),
		CreatedAt: source.GetCreateTime().AsTime().UTC().Format(time.RFC3339Nano),
		Title:     highlightMarks.Replace(source.GetTitle()),
		Body:      highlightMarks.Replace(source.GetBody()),
		Text:      highlightMarks.Replace(source.GetText()),
		Name:      highlightMarks.Replace(source.GetName()),
	}
}

func recordError(span trace.Span, err error) error {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}

	return err
}

// sleep waits for d, or until ctx ends: false then.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
