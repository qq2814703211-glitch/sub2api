package service

import (
	stderrors "errors"
	"net/http"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// UpMonAdminErrorKind classifies admin-side upstream-monitor failures so the
// handler can map each to one HTTP status and one machine-readable reason
// without string matching.
type UpMonAdminErrorKind string

const (
	UpMonAdminErrNotFound         UpMonAdminErrorKind = "UPSTREAM_MONITOR_NOT_FOUND"
	UpMonAdminErrInvalid          UpMonAdminErrorKind = "UPSTREAM_MONITOR_INVALID"
	UpMonAdminErrRevisionConflict UpMonAdminErrorKind = "UPSTREAM_MONITOR_REVISION_CONFLICT"
	UpMonAdminErrNotBindable      UpMonAdminErrorKind = "UPSTREAM_MONITOR_GROUP_NOT_BINDABLE"
	UpMonAdminErrRemoteKeyForeign UpMonAdminErrorKind = "UPSTREAM_MONITOR_REMOTE_KEY_FOREIGN"
	UpMonAdminErrUnavailable      UpMonAdminErrorKind = "UPSTREAM_MONITOR_UNAVAILABLE"
)

// UpMonAdminFailure is a classified admin error.
type UpMonAdminFailure struct {
	Kind    UpMonAdminErrorKind
	Message string
}

func (e *UpMonAdminFailure) Error() string { return e.Message }

// UpMonAdminError builds a classified admin failure.
func UpMonAdminError(kind UpMonAdminErrorKind, message string) error {
	return &UpMonAdminFailure{Kind: kind, Message: message}
}

// UpMonAdminErrorStatus maps a classified failure to its HTTP status. Unknown
// errors stay 500 so a bug is never disguised as a client mistake.
func UpMonAdminErrorStatus(err error) (int, string, string) {
	var failure *UpMonAdminFailure
	if !stderrors.As(err, &failure) {
		// A repository/connector error already carries its own HTTP mapping in
		// this codebase; fall through to the generic internal error.
		return http.StatusInternalServerError, "", infraerrors.Reason(err)
	}
	switch failure.Kind {
	case UpMonAdminErrNotFound:
		return http.StatusNotFound, string(failure.Kind), failure.Message
	case UpMonAdminErrInvalid:
		return http.StatusBadRequest, string(failure.Kind), failure.Message
	case UpMonAdminErrNotBindable, UpMonAdminErrRemoteKeyForeign:
		return http.StatusBadRequest, string(failure.Kind), failure.Message
	case UpMonAdminErrRevisionConflict:
		return http.StatusConflict, string(failure.Kind), failure.Message
	case UpMonAdminErrUnavailable:
		return http.StatusServiceUnavailable, string(failure.Kind), failure.Message
	}
	return http.StatusInternalServerError, string(failure.Kind), failure.Message
}
