package search

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
)

func TestParseQueryRefusesWhatIsNotASearch(t *testing.T) {
	relevanceCursor := encodeCursor("relevance", []any{1.5, 1.7e12, "post:1"})

	for name, test := range map[string]struct {
		request *searchv1.SearchRequest
		message string
	}{
		"no query":                 {&searchv1.SearchRequest{Query: "   "}, MsgInvalidQuery},
		"a query too long":         {&searchv1.SearchRequest{Query: strings.Repeat("é", MaxQueryLength+1)}, MsgInvalidQuery},
		"an unknown type":          {&searchv1.SearchRequest{Query: "go", Types: []searchv1.RecordType{searchv1.RecordType_RECORD_TYPE_UNSPECIFIED}}, MsgInvalidType},
		"an author not an id":      {&searchv1.SearchRequest{Query: "go", AuthorId: "bob"}, MsgInvalidAuthor},
		"a page too long":          {&searchv1.SearchRequest{Query: "go", PageSize: MaxPageSize + 1}, MsgInvalidPageSize},
		"a page of less than none": {&searchv1.SearchRequest{Query: "go", PageSize: -1}, MsgInvalidPageSize},
		"a range backwards": {&searchv1.SearchRequest{
			Query: "go", From: timestamppb.New(time.Unix(200, 0)), To: timestamppb.New(time.Unix(100, 0)),
		}, MsgInvalidRange},
		"a cursor not base64":       {&searchv1.SearchRequest{Query: "go", PageToken: "%%%"}, MsgInvalidCursor},
		"a cursor of another order": {&searchv1.SearchRequest{Query: "go", Sort: searchv1.SearchSort_SEARCH_SORT_NEWEST, PageToken: relevanceCursor}, MsgInvalidCursor},
		"a cursor of other values":  {&searchv1.SearchRequest{Query: "go", PageToken: encodeCursor("relevance", []any{"1", 2.0, "post:1"})}, MsgInvalidCursor},
		"a cursor too short":        {&searchv1.SearchRequest{Query: "go", PageToken: encodeCursor("relevance", []any{1.0, "post:1"})}, MsgInvalidCursor},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseQuery(test.request)

			assert.Equal(t, codes.InvalidArgument, status.Code(err))
			assert.Equal(t, test.message, status.Convert(err).Message())
		})
	}
}

func TestParseQueryReadsASearch(t *testing.T) {
	q, err := parseQuery(&searchv1.SearchRequest{
		Query:     "  " + strings.Repeat("é", MaxQueryLength) + " ",
		Types:     []searchv1.RecordType{searchv1.RecordType_RECORD_TYPE_POST, searchv1.RecordType_RECORD_TYPE_USER},
		Sort:      searchv1.SearchSort_SEARCH_SORT_NEWEST,
		PageToken: encodeCursor("newest", []any{1.7e12, "user:1"}),
	})
	require.NoError(t, err)

	assert.Equal(t, strings.Repeat("é", MaxQueryLength), q.text)
	assert.Equal(t, []string{"post", "user"}, q.types)
	assert.True(t, q.newest)
	assert.Equal(t, DefaultPageSize, q.size)
	assert.Equal(t, []any{1.7e12, "user:1"}, q.after)
}

// clauses are the parts of a search body, as OpenSearch reads them back from JSON.
func clauses(t *testing.T, q *query) map[string]any {
	t.Helper()

	encoded, err := json.Marshal(q.body())
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(encoded, &decoded))

	return decoded
}

func TestBodyFindsDraftsForTheirOwnerOnly(t *testing.T) {
	visitor := clauses(t, &query{text: "go", size: 20})
	assert.Contains(t, mustJSON(t, visitor["query"]), `{"bool":{"minimum_should_match":1,"should":[{"term":{"draft":false}}]}}`)

	owner := clauses(t, &query{text: "go", size: 20, viewer: "u1"})
	assert.Contains(t, mustJSON(t, owner["query"]), `{"bool":{"minimum_should_match":1,"should":[{"term":{"draft":false}},{"term":{"owner":"u1"}}]}}`)
}

func TestBodyForgivesTyposOnlyInPlainQueries(t *testing.T) {
	plain := mustJSON(t, clauses(t, &query{text: "opensaerch tutorial", size: 20})["query"])
	assert.Contains(t, plain, `"fuzziness":"AUTO"`)
	assert.Contains(t, plain, `"type":"bool_prefix"`)
	assert.Contains(t, plain, `"quote_field_suffix":".exact"`)

	for _, text := range []string{`"exact phrase"`, "go -java", "go | rust", "open*"} {
		written := mustJSON(t, clauses(t, &query{text: text, size: 20})["query"])
		assert.NotContains(t, written, "fuzziness", text)
		assert.NotContains(t, written, "bool_prefix", text)
	}

	// A word with a hyphen inside is not an exclusion
	assert.False(t, hasOperators("e-mail address"))
}

func TestBodyFiltersAndSorts(t *testing.T) {
	from, to := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	body := clauses(t, &query{text: "go", size: 10, types: []string{"comment"}, author: "a1", from: &from, to: &to, after: []any{3.5, 1.7e12, "comment:9"}})

	filters := mustJSON(t, body["query"])
	assert.Contains(t, filters, `{"terms":{"type":["comment"]}}`)
	assert.Contains(t, filters, `{"term":{"author":"a1"}}`)
	assert.Contains(t, filters, `{"range":{"createdAt":{"gte":"2026-01-01T00:00:00Z","lt":"2026-02-01T00:00:00Z"}}}`)
	assert.Equal(t, `[{"_score":"desc"},{"createdAt":"desc"},{"key":"asc"}]`, mustJSON(t, body["sort"]))
	assert.Equal(t, []any{3.5, 1.7e12, "comment:9"}, body["search_after"])
	assert.InDelta(t, 11, body["size"], 0)

	newest := clauses(t, &query{text: "go", size: 10, newest: true})
	assert.Equal(t, `[{"createdAt":"desc"},{"key":"asc"}]`, mustJSON(t, newest["sort"]))
	assert.NotContains(t, newest, "search_after")
}

func TestHighlightParts(t *testing.T) {
	parts := highlightParts("Learn \u0001Go\u0002 and \u0001open\u0002\u0001search\u0002 today")

	texts := make([]string, len(parts))
	for i, part := range parts {
		texts[i] = part.GetText()
		assert.Equal(t, i%2 == 1, part.GetMatch(), part.GetText())
	}

	assert.Equal(t, []string{"Learn ", "Go", " and ", "opensearch", " today"}, texts)
	assert.Equal(t, []string{"plain"}, []string{highlightParts("plain")[0].GetText()})
}

func TestResponsePages(t *testing.T) {
	q := &query{text: "go", size: 2}
	result := &searchResponse{}
	result.Hits.Total.Value = 7

	for i, id := range []string{"a", "b", "c"} {
		score := float64(3 - i)
		result.Hits.Hits = append(result.Hits.Hits, searchHit{
			Score:     &score,
			Source:    hitSource{Type: "post", ID: id},
			Sort:      []any{score, 1.7e12, "post:" + id},
			Highlight: map[string][]string{"body": {"\u0001go\u0002"}, "title": {"Go"}},
		})
	}

	response := q.response(result)

	require.Len(t, response.GetHits(), 2)
	assert.Equal(t, int64(7), response.GetTotalSize())
	assert.Equal(t, searchv1.RecordType_RECORD_TYPE_POST, response.GetHits()[0].GetType())
	assert.Equal(t, "a", response.GetHits()[0].GetId())
	assert.InDelta(t, 3, response.GetHits()[0].GetScore(), 0)
	assert.Equal(t, []string{"title", "body"}, []string{response.GetHits()[0].GetHighlights()[0].GetField(), response.GetHits()[0].GetHighlights()[1].GetField()})
	assert.Equal(t, response.GetHits()[1].GetCursor(), response.GetNextPageToken())

	after, err := decodeCursor(response.GetNextPageToken(), "relevance")
	require.NoError(t, err)
	assert.Equal(t, []any{2.0, 1.7e12, "post:b"}, after)

	result.Hits.Hits = result.Hits.Hits[:2]
	assert.Empty(t, q.response(result).GetNextPageToken())
}

func TestToDocumentTakesOutHighlightMarks(t *testing.T) {
	doc := toDocument(&searchv1.SearchDocument{
		Type: searchv1.RecordType_RECORD_TYPE_COMMENT, Id: "c1", AuthorId: "u1", PostId: "p1", Draft: true, OwnerId: "u2",
		CreateTime: timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)), Text: "fake \u0001match\u0002",
	})

	assert.Equal(t, document{
		Type: "comment", ID: "c1", Key: "comment:c1", Author: "u1", Post: "p1", Owner: "u2", Draft: true,
		CreatedAt: "2026-03-04T05:06:07Z", Text: "fake  match ",
	}, doc)
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()

	encoded, err := json.Marshal(value)
	require.NoError(t, err)

	return string(encoded)
}
