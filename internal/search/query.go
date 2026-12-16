package search

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/rpcerr"
)

// The limits of a search, the same in every implementation of the blog.
const (
	MaxQueryLength  = 200
	DefaultPageSize = 20
	MaxPageSize     = 50
	// maxFuzzyTerms is the most words that are matched with typos forgiven: each is a query of its own.
	maxFuzzyTerms = 10
	// snippetLength is the length, in characters, of the text of a body or comment around its matches.
	snippetLength = 160
)

// The messages of the searches that search-svc refuses.
const (
	MsgInvalidQuery    = "The query must be 1 to 200 characters."
	MsgInvalidType     = "Unknown record type."
	MsgInvalidAuthor   = "The author must be a user id."
	MsgInvalidPageSize = "The page size must be between 1 and 50."
	MsgInvalidCursor   = "Invalid cursor."
	MsgInvalidRange    = "from must be before to."
)

// The highlighter wraps each match in these: control characters, which the indexer takes out of every text (see
// toDocument), so that the parts of a highlight are told apart without HTML, which a client would have to escape.
const (
	highlightPreTag  = "\u0001"
	highlightPostTag = "\u0002"
)

// fields are the fields a query searches, a title or name weighing three times a body or comment.
var fields = []string{"title^3", "name^3", "body", "text"}

// highlighted are the fields whose highlights a hit has, in the order they are given.
var highlighted = []string{"title", "name", "body", "text"}

// The names of the record types in the index and in cursors.
var typeNames = map[searchv1.RecordType]string{
	searchv1.RecordType_RECORD_TYPE_POST:    "post",
	searchv1.RecordType_RECORD_TYPE_COMMENT: "comment",
	searchv1.RecordType_RECORD_TYPE_USER:    "user",
}

func typeName(recordType searchv1.RecordType) string { return typeNames[recordType] }

func recordType(name string) searchv1.RecordType {
	for recordType, typeName := range typeNames {
		if typeName == name {
			return recordType
		}
	}

	return searchv1.RecordType_RECORD_TYPE_UNSPECIFIED
}

// query is a search, checked.
type query struct {
	text     string
	types    []string
	author   string
	from, to *time.Time
	newest   bool
	size     int
	after    []any
	viewer   string
}

// cursor is where a page of results ends: the sort values of its last hit, under the order they were sorted by.
type cursor struct {
	Sort  string `json:"s"`
	After []any  `json:"a"`
}

func (q *query) sortName() string {
	if q.newest {
		return "newest"
	}

	return "relevance"
}

// parseQuery checks a search request: INVALID_ARGUMENT, with a message for the user, when it is not one.
func parseQuery(request *searchv1.SearchRequest) (*query, error) {
	q := &query{
		text:   strings.TrimSpace(request.GetQuery()),
		author: request.GetAuthorId(),
		newest: request.GetSort() == searchv1.SearchSort_SEARCH_SORT_NEWEST,
		size:   int(request.GetPageSize()),
		viewer: request.GetViewerId(),
	}

	if q.text == "" || utf8.RuneCountInString(q.text) > MaxQueryLength {
		return nil, rpcerr.InvalidArgument(MsgInvalidQuery)
	}

	for _, recordType := range request.GetTypes() {
		name, known := typeNames[recordType]
		if !known {
			return nil, rpcerr.InvalidArgument(MsgInvalidType)
		}

		q.types = append(q.types, name)
	}

	if q.author != "" {
		if _, err := uuid.Parse(q.author); err != nil {
			return nil, rpcerr.InvalidArgument(MsgInvalidAuthor)
		}
	}

	if request.GetFrom() != nil {
		from := request.GetFrom().AsTime()
		q.from = &from
	}

	if request.GetTo() != nil {
		to := request.GetTo().AsTime()
		q.to = &to
	}

	if q.from != nil && q.to != nil && !q.from.Before(*q.to) {
		return nil, rpcerr.InvalidArgument(MsgInvalidRange)
	}

	switch {
	case q.size == 0:
		q.size = DefaultPageSize
	case q.size < 0 || q.size > MaxPageSize:
		return nil, rpcerr.InvalidArgument(MsgInvalidPageSize)
	}

	if token := request.GetPageToken(); token != "" {
		after, err := decodeCursor(token, q.sortName())
		if err != nil {
			return nil, err
		}

		q.after = after
	}

	return q, nil
}

func encodeCursor(sort string, after []any) string {
	encoded, _ := json.Marshal(cursor{Sort: sort, After: after})

	return base64.RawURLEncoding.EncodeToString(encoded)
}

// decodeCursor reads the sort values of a cursor of this order: a score and a date (relevance), or a date (newest),
// then the record's key.
func decodeCursor(token, sort string) ([]any, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, rpcerr.InvalidArgument(MsgInvalidCursor)
	}

	var decoded cursor
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.Sort != sort {
		return nil, rpcerr.InvalidArgument(MsgInvalidCursor)
	}

	numbers := 1
	if sort == "relevance" {
		numbers = 2
	}

	if len(decoded.After) != numbers+1 {
		return nil, rpcerr.InvalidArgument(MsgInvalidCursor)
	}

	for i, value := range decoded.After {
		_, isNumber := value.(float64)
		_, isString := value.(string)

		if (i < numbers && !isNumber) || (i == numbers && !isString) {
			return nil, rpcerr.InvalidArgument(MsgInvalidCursor)
		}
	}

	return decoded.After, nil
}

// hasOperators is whether a query uses the syntax of simple_query_string ("phrase", -word, either|or, prefix*, (...)):
// it is then taken as written, without forgiving typos.
func hasOperators(text string) bool {
	if strings.ContainsAny(text, "\"|+*()~") {
		return true
	}

	for _, word := range strings.Fields(text) {
		if strings.HasPrefix(word, "-") {
			return true
		}
	}

	return false
}

// body is the OpenSearch search of a query: what it may find (the filters), how it matches (the query), how the hits
// are ordered and paged, and the highlights of each.
func (q *query) body() map[string]any {
	// Drafts, and the comments on them, only for their owner
	visible := []any{map[string]any{"term": map[string]any{"draft": false}}}
	if q.viewer != "" {
		visible = append(visible, map[string]any{"term": map[string]any{"owner": q.viewer}})
	}

	filters := []any{map[string]any{"bool": map[string]any{"should": visible, "minimum_should_match": 1}}}

	if len(q.types) > 0 {
		filters = append(filters, map[string]any{"terms": map[string]any{"type": q.types}})
	}

	if q.author != "" {
		filters = append(filters, map[string]any{"term": map[string]any{"author": q.author}})
	}

	if q.from != nil || q.to != nil {
		created := map[string]any{}

		if q.from != nil {
			created["gte"] = q.from.UTC().Format(time.RFC3339Nano)
		}

		if q.to != nil {
			created["lt"] = q.to.UTC().Format(time.RFC3339Nano)
		}

		filters = append(filters, map[string]any{"range": map[string]any{"createdAt": created}})
	}

	// Every word, in any of the fields, as written (stemmed: "posts" finds "post"), and "a phrase" exactly
	should := []any{map[string]any{"simple_query_string": map[string]any{
		"query":              q.text,
		"fields":             fields,
		"default_operator":   "and",
		"flags":              "AND|OR|NOT|PHRASE|PRECEDENCE|WHITESPACE|ESCAPE|PREFIX",
		"quote_field_suffix": ".exact",
		"lenient":            true,
		"boost":              2,
	}}}

	if !hasOperators(q.text) {
		words := strings.Fields(q.text)

		// Every word with a typo or two forgiven, by how long it is
		if len(words) <= maxFuzzyTerms {
			each := make([]any, len(words))
			for i, word := range words {
				each[i] = map[string]any{"multi_match": map[string]any{
					"query": word, "fields": fields, "fuzziness": "AUTO", "prefix_length": 1, "max_expansions": 25,
				}}
			}

			should = append(should, map[string]any{"bool": map[string]any{"must": each}})
		}

		// The last word as the start of one, as the user types it
		should = append(should, map[string]any{"multi_match": map[string]any{
			"query": q.text, "type": "bool_prefix", "fields": fields, "operator": "and",
		}})
	}

	sort := []any{map[string]any{"createdAt": "desc"}, map[string]any{"key": "asc"}}
	if !q.newest {
		sort = append([]any{map[string]any{"_score": "desc"}}, sort...)
	}

	snippet := map[string]any{"fragment_size": snippetLength, "number_of_fragments": 1, "no_match_size": snippetLength}
	whole := map[string]any{"number_of_fragments": 0}

	body := map[string]any{
		// One more than the page, to know whether there is a next page
		"size":             q.size + 1,
		"track_total_hits": true,
		"track_scores":     true,
		"_source":          []string{"type", "id"},
		"query": map[string]any{"bool": map[string]any{
			"filter":               filters,
			"should":               should,
			"minimum_should_match": 1,
		}},
		"sort": sort,
		"highlight": map[string]any{
			"pre_tags":  []string{highlightPreTag},
			"post_tags": []string{highlightPostTag},
			// The words of a phrase are matched in the .exact fields: highlighted in the fields themselves too
			"require_field_match": false,
			"fields":              map[string]any{"title": whole, "name": whole, "body": snippet, "text": snippet},
		},
	}

	if q.after != nil {
		body["search_after"] = q.after
	}

	return body
}

// response is the page of results of an OpenSearch answer.
func (q *query) response(result *searchResponse) *searchv1.SearchResponse {
	hits := result.Hits.Hits
	response := &searchv1.SearchResponse{TotalSize: result.Hits.Total.Value}

	if len(hits) > q.size {
		hits = hits[:q.size]
	}

	for _, hit := range hits {
		converted := &searchv1.SearchHit{
			Type:   recordType(hit.Source.Type),
			Id:     hit.Source.ID,
			Cursor: encodeCursor(q.sortName(), hit.Sort),
		}

		if hit.Score != nil {
			converted.Score = float32(*hit.Score)
		}

		for _, field := range highlighted {
			if fragments := hit.Highlight[field]; len(fragments) > 0 {
				converted.Highlights = append(converted.Highlights, &searchv1.Highlight{Field: field, Parts: highlightParts(fragments[0])})
			}
		}

		response.Hits = append(response.Hits, converted)
	}

	if len(result.Hits.Hits) > q.size {
		response.NextPageToken = response.Hits[len(response.Hits)-1].GetCursor()
	}

	return response
}

// highlightParts splits a highlighted fragment into the text between the matches and the matches.
func highlightParts(fragment string) []*searchv1.HighlightPart {
	var parts []*searchv1.HighlightPart

	for fragment != "" {
		start := strings.Index(fragment, highlightPreTag)
		if start < 0 {
			parts = append(parts, &searchv1.HighlightPart{Text: fragment})

			break
		}

		if start > 0 {
			parts = append(parts, &searchv1.HighlightPart{Text: fragment[:start]})
		}

		fragment = fragment[start+len(highlightPreTag):]

		end := strings.Index(fragment, highlightPostTag)
		if end < 0 {
			end = len(fragment)
		}

		// Matches that touch (two words of a phrase) are one part
		if last := len(parts) - 1; last >= 0 && parts[last].GetMatch() && start == 0 {
			parts[last].Text += fragment[:end]
		} else {
			parts = append(parts, &searchv1.HighlightPart{Text: fragment[:end], Match: true})
		}

		fragment = strings.TrimPrefix(fragment[end:], highlightPostTag)
	}

	return parts
}
