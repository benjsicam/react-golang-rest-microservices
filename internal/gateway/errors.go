package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
)

// ErrorCode is what went wrong, for programs: the `code` of every error response.
type ErrorCode string

// The codes of the errors clients see.
const (
	CodeBadRequest           ErrorCode = "BAD_REQUEST"
	CodeBadUserInput         ErrorCode = "BAD_USER_INPUT"
	CodeConflict             ErrorCode = "CONFLICT"
	CodeForbidden            ErrorCode = "FORBIDDEN"
	CodeInternalServerError  ErrorCode = "INTERNAL_SERVER_ERROR"
	CodeMethodNotAllowed     ErrorCode = "METHOD_NOT_ALLOWED"
	CodeNotFound             ErrorCode = "NOT_FOUND"
	CodePayloadTooLarge      ErrorCode = "PAYLOAD_TOO_LARGE"
	CodeServiceUnavailable   ErrorCode = "SERVICE_UNAVAILABLE"
	CodeTooManyRequests      ErrorCode = "TOO_MANY_REQUESTS"
	CodeUnauthenticated      ErrorCode = "UNAUTHENTICATED"
	CodeUnsupportedMediaType ErrorCode = "UNSUPPORTED_MEDIA_TYPE"
)

var errorCodes = []ErrorCode{
	CodeBadRequest, CodeBadUserInput, CodeConflict, CodeForbidden, CodeInternalServerError, CodeMethodNotAllowed,
	CodeNotFound, CodePayloadTooLarge, CodeServiceUnavailable, CodeTooManyRequests, CodeUnauthenticated,
	CodeUnsupportedMediaType,
}

// Schema names the ErrorCode enum in the OpenAPI document.
func (ErrorCode) Schema(registry huma.Registry) *huma.Schema {
	values := make([]any, len(errorCodes))
	for i, code := range errorCodes {
		values[i] = string(code)
	}

	return namedEnum(registry, "ErrorCode", "What went wrong, for programs", values)
}

// namedEnum registers an enum of strings as a schema of its own, and refers to it.
func namedEnum(registry huma.Registry, name, description string, values []any) *huma.Schema {
	if _, ok := registry.Map()[name]; !ok {
		schema := &huma.Schema{Type: huma.TypeString, Description: description, Enum: values}
		// Validation reads the messages of a schema from its precomputed ones
		schema.PrecomputeMessages()
		registry.Map()[name] = schema
	}

	return &huma.Schema{Ref: "#/components/schemas/" + name}
}

// httpStatuses are the HTTP statuses of the error codes.
var httpStatuses = map[ErrorCode]int{
	CodeBadRequest:           http.StatusBadRequest,
	CodeBadUserInput:         http.StatusBadRequest,
	CodeConflict:             http.StatusConflict,
	CodeForbidden:            http.StatusForbidden,
	CodeInternalServerError:  http.StatusInternalServerError,
	CodeMethodNotAllowed:     http.StatusMethodNotAllowed,
	CodeNotFound:             http.StatusNotFound,
	CodePayloadTooLarge:      http.StatusRequestEntityTooLarge,
	CodeServiceUnavailable:   http.StatusServiceUnavailable,
	CodeTooManyRequests:      http.StatusTooManyRequests,
	CodeUnauthenticated:      http.StatusUnauthorized,
	CodeUnsupportedMediaType: http.StatusUnsupportedMediaType,
}

// codeOf is the code of an HTTP status, for the statuses that have no code of their own.
func codeOf(status int) ErrorCode {
	for _, code := range errorCodes {
		if code != CodeBadUserInput && httpStatuses[code] == status {
			return code
		}
	}

	return CodeBadRequest
}

// The messages of the errors the gateway itself shows clients.
const (
	MsgCSRF                 = "Requests that change data must be JSON (content-type: application/json) or carry the X-CSRF-Protection header."
	MsgEmailTaken           = "Email taken"
	MsgInvalidResetLink     = "This password reset link is invalid or has expired."
	MsgLoginFailed          = "Unable to login"
	MsgPageArgsMixed        = "Page forward with first and after, or backward with last and before, not both."
	MsgPasswordTooShort     = "Password must be at least 8 characters."
	MsgPasswordTooLong      = "Password must be at most 72 bytes."
	MsgPostNotFound         = "Post not found."
	MsgRecordNotFound       = "Record not found."
	MsgResetPasswordFailed  = "Error resetting password. Kindly check your passwords."
	MsgSearchUnavailable    = "Search is unavailable right now. Try again in a moment."
	MsgTooManyAttempts      = "Too many attempts. Try again later."
	MsgUnauthenticated      = "Unauthorized"
	MsgUnexpected           = "Unexpected error."
	MsgUpdateEmailFailed    = "Error updating email. Kindly check the email or password provided"
	MsgUpdatePasswordFailed = "Error updating password. Kindly check your passwords."
)

// Error is the body of every error response.
type Error struct {
	StatusCode int       `json:"statusCode" example:"400"`
	Code       ErrorCode `json:"code"`
	Message    Message   `json:"message" doc:"What went wrong, for people: one message, or one per invalid field"`
	RequestID  string    `json:"requestId,omitempty" doc:"The id of the request, to quote when reporting an unexpected error"`

	headers http.Header
}

// Message is one message, or one per invalid field.
type Message []string

// MarshalJSON writes one message as a string, and several as a list.
func (m Message) MarshalJSON() ([]byte, error) {
	if len(m) == 1 {
		return jsonMarshal(m[0])
	}

	return jsonMarshal([]string(m))
}

// Schema describes a message as a string or a list of strings.
func (Message) Schema(huma.Registry) *huma.Schema {
	return &huma.Schema{
		Description: "What went wrong, for people: one message, or one per invalid field",
		OneOf:       []*huma.Schema{{Type: huma.TypeString}, {Type: huma.TypeArray, Items: &huma.Schema{Type: huma.TypeString}}},
	}
}

func (e *Error) Error() string { return strings.Join(e.Message, " ") }

// GetStatus is the HTTP status of the error.
func (e *Error) GetStatus() int { return e.StatusCode }

// GetHeaders are the headers the response adds (Retry-After, for one).
func (e *Error) GetHeaders() http.Header { return e.headers }

// apiError is an error the client caused, shown as it is.
func apiError(code ErrorCode, message string) *Error {
	return &Error{StatusCode: httpStatuses[code], Code: code, Message: Message{message}}
}

func userInputError(message string) *Error { return apiError(CodeBadUserInput, message) }

func notFoundError() *Error { return apiError(CodeNotFound, MsgRecordNotFound) }

func unauthenticated() *Error { return apiError(CodeUnauthenticated, MsgUnauthenticated) }

func tooManyRequests(retryAfter int) *Error {
	err := apiError(CodeTooManyRequests, MsgTooManyAttempts)
	err.headers = http.Header{"Retry-After": {itoa(retryAfter)}}

	return err
}

// newHumaError builds the errors that Huma answers itself (validation, a body that is not JSON or too large, an
// unknown content type, ...) and those the handlers return, as Error bodies. Validation answers 400, one message per
// invalid field.
func newHumaError(statusCode int, message string, errs ...error) huma.StatusError {
	if statusCode == http.StatusUnprocessableEntity {
		statusCode = http.StatusBadRequest
	}

	messages := make(Message, 0, len(errs))

	for _, err := range errs {
		if err == nil {
			continue
		}

		if detail, ok := errors.AsType[*huma.ErrorDetail](err); ok {
			messages = append(messages, describe(detail))

			continue
		}

		messages = append(messages, err.Error())
	}

	if len(messages) == 0 {
		messages = Message{message}
	}

	return &Error{StatusCode: statusCode, Code: codeOf(statusCode), Message: messages}
}

// describe is a validation error as a client reads it: "email: expected string to be RFC 5322 email".
func describe(detail *huma.ErrorDetail) string {
	location := detail.Location
	for _, prefix := range []string{"body.", "query.", "path."} {
		location = strings.TrimPrefix(location, prefix)
	}

	if location == "" || location == "body" {
		return detail.Message
	}

	return location + ": " + detail.Message
}

// grpcCodes are the statuses the microservices answer for a client's mistake, with a message meant for the client.
var grpcCodes = map[codes.Code]ErrorCode{
	codes.InvalidArgument:    CodeBadUserInput,
	codes.NotFound:           CodeNotFound,
	codes.PermissionDenied:   CodeForbidden,
	codes.AlreadyExists:      CodeConflict,
	codes.FailedPrecondition: CodeBadUserInput,
	codes.Aborted:            CodeConflict,
}

// clientError is what clients see of an error they caused, or of a part of the API that is down for a while
// (SERVICE_UNAVAILABLE, with a message written for them), or nil for any other error.
func clientError(err error) *Error {
	var apiErr *Error
	if errors.As(err, &apiErr) && (apiErr.StatusCode < http.StatusInternalServerError || apiErr.Code == CodeServiceUnavailable) {
		return apiErr
	}

	if s, ok := status.FromError(err); ok && s.Code() != codes.OK {
		if code, known := grpcCodes[s.Code()]; known && s.Message() != "" {
			return &Error{StatusCode: httpStatuses[code], Code: code, Message: Message{s.Message()}}
		}
	}

	return nil
}

// isNotFound is whether an error is a microservice's answer that the record does not exist.
func isNotFound(err error) bool { return status.Code(err) == codes.NotFound }

// isAlreadyExists is whether a write was refused by a unique index.
func isAlreadyExists(err error) bool { return status.Code(err) == codes.AlreadyExists }

// mask decides what clients see of an error: their own mistakes as they are, and anything else (a microservice that
// is down or failed, a timeout, a bug) as "Unexpected error." with the request's id, so that internal details do not
// reach clients but can be found in the logs, where the original error goes.
func mask(ctx context.Context, logger *slog.Logger, err error, path string) *Error {
	if shown := clientError(err); shown != nil {
		return shown
	}

	logger.ErrorContext(ctx, "Request failed", logging.Err(err), slog.String("path", path))

	return &Error{
		StatusCode: http.StatusInternalServerError,
		Code:       CodeInternalServerError,
		Message:    Message{MsgUnexpected},
		RequestID:  logging.RequestID(ctx),
	}
}
