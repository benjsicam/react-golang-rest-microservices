package search

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/opensearch-project/opensearch-go/v4"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/rpcerr"
)

// OpenSearchConfig is where the OpenSearch cluster is, from the environment.
type OpenSearchConfig struct {
	// URL is the cluster's address, such as http://opensearch:9200.
	URL      string `env:"OPENSEARCH_URL" envDefault:"http://localhost:9200"`
	Username string `env:"OPENSEARCH_USERNAME"`
	Password string `env:"OPENSEARCH_PASSWORD"`
	// Index names the index: its read alias, and the prefix of its versions (see Index).
	Index string `env:"SEARCH_INDEX" envDefault:"blog-search"`
}

// requestTimeout is how long one request to OpenSearch may take, so that a node that hangs fails the search rather
// than holding it until the gateway's deadline.
const requestTimeout = 5 * time.Second

// OpenSearch is the cluster that holds the index, over its REST API. Each request is a client span named after its
// operation (search blog-search, bulk blog-search-write), whose attributes never hold a query or a document: they are
// users' words.
type OpenSearch struct {
	client *opensearch.Client
	tracer trace.Tracer
}

// NewOpenSearch is a client of the cluster of config.
func NewOpenSearch(config OpenSearchConfig) (*OpenSearch, error) {
	client, err := opensearch.NewClient(opensearch.Config{
		Addresses:      []string{config.URL},
		Username:       config.Username,
		Password:       config.Password,
		RequestTimeout: requestTimeout,
		MaxRetries:     2,
		// 429 too: a node that sheds load says so
		RetryOnStatus: []int{http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout},
	})
	if err != nil {
		// Not the client's error, which may quote the URL, password included
		return nil, errors.New("opensearch: invalid OPENSEARCH_URL")
	}

	return &OpenSearch{client: client, tracer: otel.Tracer("search-svc/opensearch")}, nil
}

// StatusError is an answer of OpenSearch with an error status. Only its type is kept, not its reason, which can quote
// a query or a document.
type StatusError struct {
	Status int
	Type   string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("opensearch: status %d: %s", e.Status, e.Type)
}

// isStatus is whether err is an answer of this status.
func isStatus(err error, status int) bool {
	var statusErr *StatusError

	return errors.As(err, &statusErr) && statusErr.Status == status
}

// unavailable is an error as search-svc's callers see it: a cluster that cannot be reached, is overloaded, or has no
// index yet (it is being created) is rpcerr.ErrUnavailable, a failure to retry, rather than a bug.
func unavailable(err error) error {
	var statusErr *StatusError
	if errors.As(err, &statusErr) && statusErr.Status != http.StatusNotFound && statusErr.Status != http.StatusTooManyRequests && statusErr.Status < http.StatusInternalServerError {
		return err
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}

	return fmt.Errorf("%w: %w", rpcerr.ErrUnavailable, err)
}

// do sends a request, of operation on target (an index or alias, for the span), with a JSON body (or NDJSON lines),
// and decodes the JSON answer into result.
func (o *OpenSearch) do(ctx context.Context, operation, target, method, path string, body any, result any) (err error) {
	ctx, span := o.tracer.Start(ctx, operation+" "+target, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(
		attribute.String("db.system.name", "opensearch"),
		attribute.String("db.operation.name", operation),
		attribute.String("db.collection.name", target),
	))

	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}

		span.End()
	}()

	var (
		reader      io.Reader
		contentType = "application/json"
	)

	switch body := body.(type) {
	case nil:
	case *bytes.Buffer:
		reader, contentType = body, "application/x-ndjson"
	default:
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}

		reader = bytes.NewReader(encoded)
	}

	request, err := http.NewRequestWithContext(ctx, method, path, reader)
	if err != nil {
		return err
	}

	request.Header.Set("Content-Type", contentType)

	response, err := o.client.Stream(request)
	if err != nil {
		if response != nil {
			// A retryable status, then a cancelled context: the error says why
			_ = response.Body.Close()
		}

		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			// Not the URL, which may hold credentials
			err = urlErr.Err
		}

		return fmt.Errorf("opensearch: %w", err)
	}

	defer func() { _ = response.Body.Close() }()

	span.SetAttributes(attribute.Int("http.response.status_code", response.StatusCode))

	if response.StatusCode >= http.StatusMultipleChoices {
		var answer struct {
			Error json.RawMessage `json:"error"`
		}

		_ = json.NewDecoder(response.Body).Decode(&answer)

		var detail struct {
			Type string `json:"type"`
		}

		// The error is an object with a type, or a sentence ("alias [blog-search] missing"), which is not kept
		if json.Unmarshal(answer.Error, &detail) != nil || detail.Type == "" {
			detail.Type = http.StatusText(response.StatusCode)
		}

		return &StatusError{Status: response.StatusCode, Type: detail.Type}
	}

	if result == nil || method == http.MethodHead {
		return nil
	}

	return json.NewDecoder(response.Body).Decode(result)
}

// searchResponse is the part of a search's answer that search-svc reads.
type searchResponse struct {
	Hits struct {
		Total struct {
			Value int64 `json:"value"`
		} `json:"total"`
		Hits []searchHit `json:"hits"`
	} `json:"hits"`
}

type searchHit struct {
	Score     *float64            `json:"_score"`
	Source    hitSource           `json:"_source"`
	Sort      []any               `json:"sort"`
	Highlight map[string][]string `json:"highlight"`
}

type hitSource struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// Search runs a search on an index or alias.
func (o *OpenSearch) Search(ctx context.Context, target string, body any) (*searchResponse, error) {
	result := &searchResponse{}

	if err := o.do(ctx, "search", target, http.MethodPost, "/"+url.PathEscape(target)+"/_search", body, result); err != nil {
		return nil, unavailable(err)
	}

	return result, nil
}

// bulkAction is one action of a bulk request: a document to index, or one to delete, at a version.
type bulkAction struct {
	ID       string
	Version  int64
	Document any // nil to delete
}

type bulkResponse struct {
	Items []map[string]struct {
		ID     string `json:"_id"`
		Status int    `json:"status"`
		Result string `json:"result"`
		Error  *struct {
			Type string `json:"type"`
		} `json:"error"`
	} `json:"items"`
}

// Bulk applies actions to the index of a write alias, with external versions: an action older than the document's
// version (a change indexed twice, the later first) is refused with 409 and changes nothing, which is what it should
// do. It returns the ids of the actions that failed otherwise, and how many failed of each error type.
func (o *OpenSearch) Bulk(ctx context.Context, alias string, actions []bulkAction) ([]string, map[string]int, error) {
	var body bytes.Buffer

	encoder := json.NewEncoder(&body)

	for _, action := range actions {
		meta := map[string]any{"_id": action.ID, "version": action.Version, "version_type": "external"}

		var err error
		if action.Document == nil {
			err = encoder.Encode(map[string]any{"delete": meta})
		} else {
			err = errors.Join(encoder.Encode(map[string]any{"index": meta}), encoder.Encode(action.Document))
		}

		if err != nil {
			return nil, nil, err
		}
	}

	result := &bulkResponse{}

	// require_alias: if the index is gone, writing must fail rather than create an index without its mappings
	if err := o.do(ctx, "bulk", alias, http.MethodPost, "/"+url.PathEscape(alias)+"/_bulk?require_alias=true", &body, result); err != nil {
		return nil, nil, unavailable(err)
	}

	var failed []string

	failures := map[string]int{}

	for _, item := range result.Items {
		for _, outcome := range item {
			switch {
			case outcome.Status < http.StatusMultipleChoices, outcome.Status == http.StatusConflict:
			case outcome.Status == http.StatusNotFound && outcome.Result == "not_found":
				// A delete of a document that was never indexed
			default:
				failed = append(failed, outcome.ID)
				errorType := strconv.Itoa(outcome.Status)

				if outcome.Error != nil {
					errorType = outcome.Error.Type
				}

				failures[errorType]++
			}
		}
	}

	// require_alias refuses each action when the index is gone: the index is to be created again, not the actions
	// retried one by one
	if failures["index_not_found_exception"] > 0 {
		return nil, nil, unavailable(&StatusError{Status: http.StatusNotFound, Type: "index_not_found_exception"})
	}

	return failed, failures, nil
}

// exists is whether an index exists.
func (o *OpenSearch) exists(ctx context.Context, index string) (bool, error) {
	err := o.do(ctx, "indices.exists", index, http.MethodHead, "/"+url.PathEscape(index), nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return false, nil
	}

	return err == nil, err
}

// create creates an index, with its settings and mappings.
func (o *OpenSearch) create(ctx context.Context, index string, definition json.RawMessage) error {
	err := o.do(ctx, "indices.create", index, http.MethodPut, "/"+url.PathEscape(index), definition, nil)

	var statusErr *StatusError
	if errors.As(err, &statusErr) && statusErr.Type == "resource_already_exists_exception" {
		return nil
	}

	return err
}

// filled is whether an index has every record: whether markFilled marked it.
func (o *OpenSearch) filled(ctx context.Context, index string) (bool, error) {
	var result map[string]struct {
		Mappings struct {
			Meta struct {
				Filled bool `json:"filled"`
			} `json:"_meta"`
		} `json:"mappings"`
	}

	if err := o.do(ctx, "indices.get_mapping", index, http.MethodGet, "/"+url.PathEscape(index)+"/_mapping", nil, &result); err != nil {
		return false, err
	}

	return result[index].Mappings.Meta.Filled, nil
}

// markFilled marks an index as having every record, in its mapping's metadata, so that it survives restarts of
// search-svc: until then, each start fills it again.
func (o *OpenSearch) markFilled(ctx context.Context, index string) error {
	return o.do(ctx, "indices.put_mapping", index, http.MethodPut, "/"+url.PathEscape(index)+"/_mapping", map[string]any{"_meta": map[string]any{"filled": true}}, nil)
}

// aliased are the indices an alias points to: none when it does not exist.
func (o *OpenSearch) aliased(ctx context.Context, alias string) ([]string, error) {
	result := map[string]json.RawMessage{}

	err := o.do(ctx, "indices.get_alias", alias, http.MethodGet, "/_alias/"+url.PathEscape(alias), nil, &result)
	if isStatus(err, http.StatusNotFound) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	indices := make([]string, 0, len(result))
	for index := range result {
		indices = append(indices, index)
	}

	return indices, nil
}

// updateAliases applies alias actions at once (POST /_aliases): a search sees the old index or the new one, never
// neither.
func (o *OpenSearch) updateAliases(ctx context.Context, actions ...map[string]any) error {
	return o.do(ctx, "indices.update_aliases", "_aliases", http.MethodPost, "/_aliases", map[string]any{"actions": actions}, nil)
}

// delete deletes an index.
func (o *OpenSearch) delete(ctx context.Context, index string) error {
	return o.do(ctx, "indices.delete", index, http.MethodDelete, "/"+url.PathEscape(index), nil, nil)
}

// Refresh makes what was indexed searchable now, rather than within the index's refresh interval: for tests.
func (o *OpenSearch) Refresh(ctx context.Context, target string) error {
	return o.do(ctx, "indices.refresh", target, http.MethodPost, "/"+url.PathEscape(target)+"/_refresh", nil, nil)
}
