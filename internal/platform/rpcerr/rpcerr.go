// Package rpcerr turns the errors of the services into the gRPC statuses their callers get. The messages are the
// services' own: never the database's, which name tables, columns and values.
package rpcerr

import (
	"context"
	"errors"
	"net"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/entitycache"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/query"
)

// The messages of the errors the services answer with.
const (
	MsgConflictingChange    = "Conflicting change. Try again."
	MsgInternal             = "Internal error."
	MsgInvalidData          = "Invalid data."
	MsgRecordExists         = "Record already exists."
	MsgRecordNotFound       = "Record not found."
	MsgRelatedRecordMissing = "A related record does not exist."
	MsgServiceUnavailable   = "Service unavailable."
)

// NotFound is the status of a record that does not exist.
func NotFound() error { return status.Error(codes.NotFound, MsgRecordNotFound) }

// InvalidArgument is the status of a request the caller got wrong.
func InvalidArgument(message string) error { return status.Error(codes.InvalidArgument, message) }

// ErrUnavailable marks the errors of a backend that is down or overloaded, other than the database and the cache
// (OpenSearch, for search-svc): UNAVAILABLE, a failure the caller may retry. The error it wraps is logged.
var ErrUnavailable = errors.New("backend unavailable")

// clientCodes are the statuses of mistakes of the caller rather than the service: logged as warnings.
var clientCodes = map[codes.Code]bool{
	codes.Canceled:           true,
	codes.InvalidArgument:    true,
	codes.NotFound:           true,
	codes.AlreadyExists:      true,
	codes.PermissionDenied:   true,
	codes.FailedPrecondition: true,
	codes.Aborted:            true,
	codes.OutOfRange:         true,
	codes.Unauthenticated:    true,
}

// IsClientError is whether a status code is the caller's mistake.
func IsClientError(code codes.Code) bool { return clientCodes[code] }

// FromError is the status of any error: statuses as they are, query errors INVALID_ARGUMENT, a write the cache held
// back UNAVAILABLE, database errors their own status, and anything else INTERNAL.
func FromError(err error) *status.Status {
	if err == nil {
		return nil
	}

	if s, ok := status.FromError(err); ok {
		return s
	}

	var queryErr *query.Error

	var pgErr *pgconn.PgError

	var netErr net.Error

	switch {
	case errors.As(err, &queryErr):
		return status.New(codes.InvalidArgument, queryErr.Message)
	case errors.Is(err, entitycache.ErrUnavailable), errors.Is(err, ErrUnavailable):
		return status.New(codes.Unavailable, MsgServiceUnavailable)
	case errors.Is(err, pgx.ErrNoRows):
		return status.New(codes.NotFound, MsgRecordNotFound)
	case errors.Is(err, context.Canceled):
		return status.New(codes.Canceled, context.Canceled.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.New(codes.DeadlineExceeded, context.DeadlineExceeded.Error())
	case errors.As(err, &pgErr):
		return fromPgError(pgErr)
	case pgconn.SafeToRetry(err), pgconn.Timeout(err), errors.As(err, &netErr):
		return status.New(codes.Unavailable, MsgServiceUnavailable)
	default:
		var connectErr *pgconn.ConnectError
		if errors.As(err, &connectErr) {
			return status.New(codes.Unavailable, MsgServiceUnavailable)
		}

		return status.New(codes.Internal, MsgInternal)
	}
}

// fromPgError is the status of an error PostgreSQL answered with, by its SQLSTATE
// (https://www.postgresql.org/docs/current/errcodes-appendix.html).
func fromPgError(err *pgconn.PgError) *status.Status {
	switch class := err.Code[:2]; {
	case err.Code == "23505":
		return status.New(codes.AlreadyExists, MsgRecordExists)
	case err.Code == "23503":
		return status.New(codes.FailedPrecondition, MsgRelatedRecordMissing)
	case err.Code == "40001", err.Code == "40P01":
		return status.New(codes.Aborted, MsgConflictingChange)
	case class == "22", class == "23":
		return status.New(codes.InvalidArgument, MsgInvalidData)
	case class == "08", class == "53", class == "57":
		// The database cannot be reached, is out of resources or shutting down
		return status.New(codes.Unavailable, MsgServiceUnavailable)
	default:
		return status.New(codes.Internal, MsgInternal)
	}
}
