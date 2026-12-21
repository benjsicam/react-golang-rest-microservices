package search

import (
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
)

// MappingVersion is the version of index.json, the index's settings and mappings, which are the same in every
// implementation of the blog. Change it with them: search-svc then builds an index of the new version beside the one
// it serves, fills it, and swaps to it.
const MappingVersion = 1

// definition is the index's settings and mappings.
//
//go:embed index.json
var definition []byte

// Index is the search index: one OpenSearch index per mapping version (blog-search-v1, ...), a read alias that
// searches use (blog-search), and a write alias that indexing uses (blog-search-write). Both point to the current
// version, except while it fills: the read alias stays on the previous version until every record is in the new one.
type Index struct {
	OpenSearch *OpenSearch
	// Alias is the read alias.
	Alias string
	// WriteAlias is the write alias.
	WriteAlias string
	// Name is the index of the current version.
	Name   string
	logger *slog.Logger
}

// NewIndex is the index whose aliases are named after prefix.
func NewIndex(openSearch *OpenSearch, prefix string, logger *slog.Logger) *Index {
	return &Index{
		OpenSearch: openSearch,
		Alias:      prefix,
		WriteAlias: prefix + "-write",
		Name:       fmt.Sprintf("%s-v%d", prefix, MappingVersion),
		logger:     logger,
	}
}

// Prepare creates the current version if it does not exist, and points the write alias to it. It returns whether the
// version is to be filled, because it has not been filled yet: then every record is queued again (see Indexer), and
// the read alias moves to it once they are all indexed (Promote, which marks it filled). With no previous version to
// serve meanwhile, the read alias moves to it at once, and searches find more records as it fills. A fill that
// stopped before every feed queued its records (a service down, search-svc restarted) starts over.
func (i *Index) Prepare(ctx context.Context) (bool, error) {
	exists, err := i.OpenSearch.exists(ctx, i.Name)
	if err != nil {
		return false, err
	}

	if !exists {
		if err := i.OpenSearch.create(ctx, i.Name, definition); err != nil {
			return false, err
		}

		i.logger.InfoContext(ctx, "Created the search index", slog.String("index", i.Name))
	}

	writing, err := i.OpenSearch.aliased(ctx, i.WriteAlias)
	if err != nil {
		return false, err
	}

	if !slices.Equal(writing, []string{i.Name}) {
		if err := i.OpenSearch.updateAliases(ctx, moveAlias(i.WriteAlias, writing, i.Name)...); err != nil {
			return false, err
		}
	}

	filled, err := i.OpenSearch.filled(ctx, i.Name)
	if err != nil {
		return false, err
	}

	reading, err := i.OpenSearch.aliased(ctx, i.Alias)
	if err != nil {
		return false, err
	}

	switch {
	case filled && slices.Contains(reading, i.Name):
		return false, nil
	case len(reading) == 0:
		return true, i.OpenSearch.updateAliases(ctx, moveAlias(i.Alias, nil, i.Name)...)
	default:
		return true, nil
	}
}

// Promote moves the read alias to the current version, once it has every record, marks the version filled, and
// deletes the versions it leaves.
func (i *Index) Promote(ctx context.Context) error {
	reading, err := i.OpenSearch.aliased(ctx, i.Alias)
	if err != nil {
		return err
	}

	if !slices.Equal(reading, []string{i.Name}) {
		if err := i.OpenSearch.updateAliases(ctx, moveAlias(i.Alias, reading, i.Name)...); err != nil {
			return err
		}

		i.logger.InfoContext(ctx, "Searches use the new search index", slog.String("index", i.Name))
	}

	// Last: should it fail, the fill starts over, which changes nothing but the time it takes
	if err := i.OpenSearch.markFilled(ctx, i.Name); err != nil {
		return err
	}

	for _, old := range reading {
		if old == i.Name {
			continue
		}

		// The new version serves already: an old one left behind only takes space
		if err := i.OpenSearch.delete(ctx, old); err != nil {
			i.logger.WarnContext(ctx, "Failed to delete an old search index", slog.String("index", old), logging.Err(err))
		}
	}

	return nil
}

// Ping checks that the cluster answers, for the health service.
func (i *Index) Ping(ctx context.Context) error {
	return i.OpenSearch.do(ctx, "ping", "cluster", http.MethodHead, "/", nil, nil)
}

// moveAlias are the actions that point alias to index only, from the indices it pointed to.
func moveAlias(alias string, from []string, index string) []map[string]any {
	actions := make([]map[string]any, 0, len(from)+1)

	for _, old := range from {
		if old != index {
			actions = append(actions, map[string]any{"remove": map[string]any{"index": old, "alias": alias}})
		}
	}

	return append(actions, map[string]any{"add": map[string]any{"index": index, "alias": alias}})
}
