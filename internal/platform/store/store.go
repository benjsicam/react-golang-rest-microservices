// Package store is the data access shared by the services that own a table: pages, lookups by id, counts, inserts,
// updates and deletes of one model, with the reads by id going through the entity cache and the writes uncaching
// what they change.
package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/entitycache"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/query"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/rpcerr"
)

// DeleteBatchSize is how many records DeleteMany and UpdateMany look up, uncache and change at a time. A variable, so
// that tests can make batches small.
var DeleteBatchSize = 1000 //nolint:gochecknoglobals // tests set it

// DB is what the store needs of a pool of connections (pgxpool.Pool, or a transaction in tests).
type DB interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Value is the new value of a column in an insert or an update.
type Value struct {
	Column string
	Value  any
}

// Table is a model's table, the columns its records are read from (of the table aliased query.Alias), and how to
// read a record from them.
type Table[T any] struct {
	DB      DB
	Model   *query.Model
	Columns []string
	Scan    func(pgx.CollectableRow) (T, error)
	ID      func(T) string
	Cache   *entitycache.Cache[T]
}

// SelectList is the columns, of the table aliased query.Alias, as a SELECT list.
func SelectList(columns []string) string {
	quoted := make([]string, len(columns))
	for i, column := range columns {
		quoted[i] = query.Alias + "." + pgx.Identifier{column}.Sanitize()
	}

	return strings.Join(quoted, ", ")
}

func (t *Table[T]) selectList() string { return SelectList(t.Columns) }

func (t *Table[T]) collect(ctx context.Context, sql string, args ...any) ([]T, error) {
	rows, err := t.DB.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}

	return pgx.CollectRows(rows, t.Scan)
}

// List is a page of records (see query.Model.Page).
func (t *Table[T]) List(ctx context.Context, request query.PageRequest) ([]T, query.PageInfo, error) {
	statement, err := t.Model.Page(t.selectList(), request)
	if err != nil {
		return nil, query.PageInfo{}, err
	}

	records, err := t.collect(ctx, statement.SQL, statement.Args...)
	if err != nil {
		return nil, query.PageInfo{}, err
	}

	page, info := query.Paginate(statement, records, t.ID)

	return page, info, nil
}

// ids are the valid UUIDs among ids: no record has any other.
func ids(values []string) []uuid.UUID {
	result := make([]uuid.UUID, 0, len(values))

	for _, value := range values {
		if id, err := uuid.Parse(value); err == nil {
			result = append(result, id)
		}
	}

	return result
}

// load reads the records of these ids from the database, in id order.
func (t *Table[T]) load(ctx context.Context, values []string) ([]T, error) {
	valid := ids(values)
	if len(valid) == 0 {
		return nil, nil
	}

	return t.collect(ctx, "SELECT "+t.selectList()+" FROM "+t.Model.Table+" AS "+query.Alias+
		" WHERE "+query.Alias+".id = ANY($1::uuid[]) ORDER BY "+query.Alias+".id", valid)
}

// Load reads the records of these ids that exist from the database, in id order, never from the cache.
func (t *Table[T]) Load(ctx context.Context, ids []string) ([]T, error) { return t.load(ctx, ids) }

// Get is the record of id, from the cache when it holds it. ok is false when there is none.
func (t *Table[T]) Get(ctx context.Context, id string) (T, bool, error) {
	return t.Cache.Get(ctx, id, func(ctx context.Context, id string) (T, bool, error) {
		records, err := t.load(ctx, []string{id})
		if err != nil || len(records) == 0 {
			var zero T

			return zero, false, err
		}

		return records[0], true, nil
	})
}

// GetMany are the records of these ids that exist, in id order, those the cache holds from it and the others with
// one query.
func (t *Table[T]) GetMany(ctx context.Context, ids []string) ([]T, error) {
	records, err := t.Cache.GetMany(ctx, ids, t.load)
	if err != nil {
		return nil, err
	}

	sortByID(records, t.ID)

	return records, nil
}

// First is the first record (by id) a where input matches, read with these columns and scan, from the database.
func First[T any](ctx context.Context, db DB, model *query.Model, columns []string, scan func(pgx.CollectableRow) (T, error), where string) (T, bool, error) {
	var zero T

	args := &query.Args{}

	condition, err := model.Where(where, args)
	if err != nil {
		return zero, false, err
	}

	rows, err := db.Query(ctx, "SELECT "+SelectList(columns)+" FROM "+model.Table+" AS "+query.Alias+" WHERE "+condition+
		" ORDER BY "+query.Alias+".id LIMIT 1", args.Values()...)
	if err != nil {
		return zero, false, err
	}

	record, err := pgx.CollectOneRow(rows, scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return zero, false, nil
	}

	return record, err == nil, err
}

// Count is how many records a where input matches.
func (t *Table[T]) Count(ctx context.Context, where string) (int32, error) {
	args := &query.Args{}

	condition, err := t.Model.Where(where, args)
	if err != nil {
		return 0, err
	}

	var count int64

	err = t.DB.QueryRow(ctx, "SELECT count(*) FROM "+t.Model.Table+" AS "+query.Alias+" WHERE "+condition, args.Values()...).Scan(&count)

	return int32(min(count, 1<<31-1)), err
}

// Insert creates a record with a new id (a UUIDv7, which sorts by creation time) and these values. Nothing is
// uncached: misses are never cached.
func (t *Table[T]) Insert(ctx context.Context, values ...Value) (T, error) {
	id, err := uuid.NewV7()
	if err != nil {
		var zero T

		return zero, err
	}

	now := time.Now()
	values = append([]Value{{Column: "id", Value: id}, {Column: "created_at", Value: now}, {Column: "updated_at", Value: now}}, values...)

	columns := make([]string, len(values))
	placeholders := make([]string, len(values))
	args := &query.Args{}

	for i, value := range values {
		columns[i] = pgx.Identifier{value.Column}.Sanitize()
		placeholders[i] = args.Add(value.Value)
	}

	rows, err := t.DB.Query(ctx, "INSERT INTO "+t.Model.Table+" AS "+query.Alias+" ("+strings.Join(columns, ", ")+") VALUES ("+
		strings.Join(placeholders, ", ")+") RETURNING "+t.selectList(), args.Values()...)
	if err != nil {
		var zero T

		return zero, err
	}

	return pgx.CollectOneRow(rows, t.Scan)
}

// Update sets these values of the record of id, increments its version and uncaches it. NOT_FOUND when there is no
// such record. The update does not happen if the record cannot be uncached (entitycache.ErrUnavailable).
func (t *Table[T]) Update(ctx context.Context, id string, values ...Value) (T, error) {
	var record T

	key, err := uuid.Parse(id)
	if err != nil {
		return record, rpcerr.NotFound()
	}

	var exists bool
	if err := t.DB.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+t.Model.Table+" WHERE id = $1)", key).Scan(&exists); err != nil {
		return record, err
	}

	if !exists {
		return record, rpcerr.NotFound()
	}

	args := &query.Args{}
	assignments := []string{`"version" = ` + query.Alias + `."version" + 1`, `"updated_at" = ` + args.Add(time.Now())}

	for _, value := range values {
		assignments = append(assignments, pgx.Identifier{value.Column}.Sanitize()+" = "+args.Add(value.Value))
	}

	sql := "UPDATE " + t.Model.Table + " AS " + query.Alias + " SET " + strings.Join(assignments, ", ") +
		" WHERE " + query.Alias + ".id = " + args.Add(key) + " RETURNING " + t.selectList()

	err = t.Cache.Write(ctx, []string{key.String()}, func(ctx context.Context) error {
		rows, err := t.DB.Query(ctx, sql, args.Values()...)
		if err != nil {
			return err
		}

		record, err = pgx.CollectOneRow(rows, t.Scan)
		// Deleted since it was looked up
		if errors.Is(err, pgx.ErrNoRows) {
			return rpcerr.NotFound()
		}

		return err
	})

	return record, err
}

// DeleteMany deletes the records a where input (required) matches, and uncaches them. It works in batches of
// DeleteBatchSize: each looks its ids up first, to uncache exactly the records it deletes, until a batch is not full.
func (t *Table[T]) DeleteMany(ctx context.Context, where string) (int32, error) {
	parsed, err := query.ParseWhere(where)
	if err != nil {
		return 0, err
	}

	if len(parsed) == 0 {
		return 0, rpcerr.InvalidArgument(query.MsgWhereRequired)
	}

	var deleted int64

	for {
		args := &query.Args{}

		condition, err := t.Model.Condition(parsed, args)
		if err != nil {
			return int32(deleted), err
		}

		rows, err := t.DB.Query(ctx, "SELECT "+query.Alias+".id::text FROM "+t.Model.Table+" AS "+query.Alias+" WHERE "+condition+
			" ORDER BY "+query.Alias+".id LIMIT "+args.Add(DeleteBatchSize), args.Values()...)
		if err != nil {
			return int32(deleted), err
		}

		batch, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return int32(deleted), err
		}

		if len(batch) == 0 {
			return int32(deleted), nil
		}

		// The filter again, with the ids: a record changed since it was looked up so that it no longer matches stays
		deleteArgs := &query.Args{}

		condition, err = t.Model.Condition(parsed, deleteArgs)
		if err != nil {
			return int32(deleted), err
		}

		sql := "DELETE FROM " + t.Model.Table + " AS " + query.Alias + " WHERE " + condition + " AND " + query.Alias + ".id = ANY(" + deleteArgs.Add(batch) + "::uuid[])"

		err = t.Cache.Write(ctx, batch, func(ctx context.Context) error {
			tag, err := t.DB.Exec(ctx, sql, deleteArgs.Values()...)
			deleted += tag.RowsAffected()

			return err
		})
		if err != nil {
			return int32(deleted), err
		}

		if len(batch) < DeleteBatchSize {
			return int32(deleted), nil
		}
	}
}

// UpdateMany sets these values on the records a where input (required) matches, and uncaches them. Unlike Update,
// it leaves version and updated_at alone: it is for what the service keeps about other services' records, not a
// change of the records themselves. It works in batches of DeleteBatchSize, as DeleteMany does, and returns how many
// records matched, the count so far on an error.
func (t *Table[T]) UpdateMany(ctx context.Context, where string, values ...Value) (int32, error) {
	parsed, err := query.ParseWhere(where)
	if err != nil {
		return 0, err
	}

	if len(parsed) == 0 {
		return 0, rpcerr.InvalidArgument(query.MsgWhereRequired)
	}

	var (
		updated int64
		after   string
	)

	for {
		args := &query.Args{}

		condition, err := t.Model.Condition(parsed, args)
		if err != nil {
			return int32(updated), err
		}

		// By id, after the last batch: the update does not take records out of what the filter matches, so the
		// batches move on rather than find the same records again
		if after != "" {
			condition += " AND " + query.Alias + ".id > " + args.Add(after) + "::uuid"
		}

		rows, err := t.DB.Query(ctx, "SELECT "+query.Alias+".id::text FROM "+t.Model.Table+" AS "+query.Alias+" WHERE "+condition+
			" ORDER BY "+query.Alias+".id LIMIT "+args.Add(DeleteBatchSize), args.Values()...)
		if err != nil {
			return int32(updated), err
		}

		batch, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return int32(updated), err
		}

		if len(batch) == 0 {
			return int32(updated), nil
		}

		updateArgs := &query.Args{}
		assignments := make([]string, len(values))

		for i, value := range values {
			assignments[i] = pgx.Identifier{value.Column}.Sanitize() + " = " + updateArgs.Add(value.Value)
		}

		// The filter again, with the ids: a record changed since it was looked up so that it no longer matches stays
		// as it is, as in DeleteMany
		updateCondition, err := t.Model.Condition(parsed, updateArgs)
		if err != nil {
			return int32(updated), err
		}

		sql := "UPDATE " + t.Model.Table + " AS " + query.Alias + " SET " + strings.Join(assignments, ", ") +
			" WHERE " + updateCondition + " AND " + query.Alias + ".id = ANY(" + updateArgs.Add(batch) + "::uuid[])"

		err = t.Cache.Write(ctx, batch, func(ctx context.Context) error {
			tag, err := t.DB.Exec(ctx, sql, updateArgs.Values()...)
			updated += tag.RowsAffected()

			return err
		})
		if err != nil {
			return int32(updated), err
		}

		if len(batch) < DeleteBatchSize {
			return int32(updated), nil
		}

		after = batch[len(batch)-1]
	}
}

func sortByID[T any](records []T, id func(T) string) {
	slices.SortFunc(records, func(a, b T) int { return strings.Compare(id(a), id(b)) })
}
