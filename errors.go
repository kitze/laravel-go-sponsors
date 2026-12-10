package sponsors

import (
	"errors"
	"fmt"
	"net/http"
)

// Sentinel error kinds returned by the sponsors package.
var (
	ErrInvalidConfig          = errors.New("sponsors: invalid configuration")
	ErrInvalidInput           = errors.New("sponsors: invalid input")
	ErrUnderpayment           = errors.New("sponsors: paid amount is less than expected amount")
	ErrNotFound               = errors.New("sponsors: booking not found")
	ErrSpotlightLifetimeTaken = errors.New("sponsors: spotlight slot is permanently claimed by a lifetime sponsor")
	ErrGridCapacityFull       = errors.New("sponsors: all grid sponsor slots are currently full")
	ErrRefundRequired         = errors.New("sponsors: paid booking could not be fulfilled and requires a refund")
	ErrConflict               = errors.New("sponsors: booking conflict")
	ErrRateLimited            = errors.New("sponsors: rate limit exceeded")
	ErrRemoteFeed             = errors.New("sponsors: remote sponsor feed error")
	ErrStorage                = errors.New("sponsors: storage operation failed")
)

// Error is a structured domain error carrying an HTTP status code and sentinel Kind.
type Error struct {
	Kind          error
	Status        int
	Message       string
	ExpectedCents int64
	PaidCents     int64
	Cause         error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Kind != nil {
		return e.Kind.Error()
	}
	return "sponsors error"
}

// StatusCode returns the HTTP status code associated with this error.
func (e *Error) StatusCode() int {
	if e == nil || e.Status == 0 {
		return http.StatusInternalServerError
	}
	return e.Status
}

// Unwrap returns the underlying Cause error if set, otherwise Kind.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return e.Kind
}

// Is allows errors.Is matching against both the sentinel Kind and Cause.
func (e *Error) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == e.Kind || (e.Cause != nil && errors.Is(e.Cause, target))
}

func invalidConfigError(msg string) error {
	return &Error{
		Kind:    ErrInvalidConfig,
		Status:  http.StatusInternalServerError,
		Message: "Sponsors configuration is invalid: " + msg,
	}
}

func invalidInputError(msg string) error {
	return &Error{
		Kind:    ErrInvalidInput,
		Status:  http.StatusUnprocessableEntity,
		Message: "Invalid sponsor input: " + msg,
	}
}

func underpaymentError(expectedCents, paidCents int64) error {
	return &Error{
		Kind:          ErrUnderpayment,
		Status:        http.StatusUnprocessableEntity,
		ExpectedCents: expectedCents,
		PaidCents:     paidCents,
		Message:       fmt.Sprintf("Paid amount (%d cents) is less than expected amount (%d cents).", paidCents, expectedCents),
	}
}

func notFoundError() error {
	return &Error{
		Kind:    ErrNotFound,
		Status:  http.StatusNotFound,
		Message: "Sponsor booking not found.",
	}
}

func spotlightLifetimeTakenError() error {
	return &Error{
		Kind:    ErrSpotlightLifetimeTaken,
		Status:  http.StatusConflict,
		Message: "Spotlight slot is permanently claimed by a lifetime sponsor.",
	}
}

func gridCapacityFullError() error {
	return &Error{
		Kind:    ErrGridCapacityFull,
		Status:  http.StatusConflict,
		Message: "All grid sponsor slots are currently full.",
	}
}

func refundRequiredError(reason string) error {
	return &Error{
		Kind:    ErrRefundRequired,
		Status:  http.StatusConflict,
		Message: "Paid sponsor booking could not be fulfilled and requires a refund: " + reason,
	}
}

func conflictError(msg string) error {
	return &Error{
		Kind:    ErrConflict,
		Status:  http.StatusConflict,
		Message: "Sponsor booking conflict: " + msg,
	}
}

func rateLimitedError(msg string) error {
	return &Error{
		Kind:    ErrRateLimited,
		Status:  http.StatusTooManyRequests,
		Message: "Sponsor rate limit exceeded: " + msg,
	}
}

func remoteFeedError(msg string) error {
	return &Error{
		Kind:    ErrRemoteFeed,
		Status:  http.StatusBadGateway,
		Message: "Remote sponsor feed error: " + msg,
	}
}

func storageError(cause error) error {
	return &Error{
		Kind:    ErrStorage,
		Status:  http.StatusInternalServerError,
		Message: "Sponsor storage operation failed.",
		Cause:   cause,
	}
}
