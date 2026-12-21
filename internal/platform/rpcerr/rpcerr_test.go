package rpcerr_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/entitycache"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/query"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/rpcerr"
)

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestFromError(t *testing.T) {
	tests := []struct {
		err     error
		code    codes.Code
		message string
	}{
		{status.Error(codes.PermissionDenied, "no"), codes.PermissionDenied, "no"},
		{&query.Error{Message: "Invalid cursor."}, codes.InvalidArgument, "Invalid cursor."},
		{fmt.Errorf("guard: %w", entitycache.ErrUnavailable), codes.Unavailable, rpcerr.MsgServiceUnavailable},
		{fmt.Errorf("%w: opensearch: connection refused", rpcerr.ErrUnavailable), codes.Unavailable, rpcerr.MsgServiceUnavailable},
		{pgx.ErrNoRows, codes.NotFound, rpcerr.MsgRecordNotFound},
		{context.Canceled, codes.Canceled, "context canceled"},
		{context.DeadlineExceeded, codes.DeadlineExceeded, "context deadline exceeded"},
		{&pgconn.PgError{Code: "23505", Message: `duplicate key value violates unique constraint "users_email_key"`}, codes.AlreadyExists, rpcerr.MsgRecordExists},
		{&pgconn.PgError{Code: "23503"}, codes.FailedPrecondition, rpcerr.MsgRelatedRecordMissing},
		{&pgconn.PgError{Code: "40001"}, codes.Aborted, rpcerr.MsgConflictingChange},
		{&pgconn.PgError{Code: "40P01"}, codes.Aborted, rpcerr.MsgConflictingChange},
		{&pgconn.PgError{Code: "22P02"}, codes.InvalidArgument, rpcerr.MsgInvalidData},
		{&pgconn.PgError{Code: "23502"}, codes.InvalidArgument, rpcerr.MsgInvalidData},
		{&pgconn.PgError{Code: "57P01"}, codes.Unavailable, rpcerr.MsgServiceUnavailable},
		{&pgconn.PgError{Code: "53300"}, codes.Unavailable, rpcerr.MsgServiceUnavailable},
		{&pgconn.PgError{Code: "42P01"}, codes.Internal, rpcerr.MsgInternal},
		{timeoutError{}, codes.Unavailable, rpcerr.MsgServiceUnavailable},
		{errors.New("boom"), codes.Internal, rpcerr.MsgInternal},
	}

	for _, test := range tests {
		s := rpcerr.FromError(test.err)
		assert.Equal(t, test.code, s.Code(), test.err.Error())
		assert.Equal(t, test.message, s.Message(), test.err.Error())
	}

	assert.Nil(t, rpcerr.FromError(nil))
	assert.True(t, rpcerr.IsClientError(codes.NotFound))
	assert.False(t, rpcerr.IsClientError(codes.Internal))
	assert.Equal(t, codes.NotFound, status.Code(rpcerr.NotFound()))
	assert.Equal(t, codes.InvalidArgument, status.Code(rpcerr.InvalidArgument("x")))
}
