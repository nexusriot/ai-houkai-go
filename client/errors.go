package client

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Error is an answer of the server with an error status.
type Error struct {
	Status  int    // the HTTP status; 0 when the answer could not be read as one
	Message string // the server's "error", or the status text when it sent none
	// Code is the server's own word for the reason where it gives one:
	// "read_only", "not_in_profile", "quota_exceeded", "busy".
	Code      string
	Hint      string // what to do about it, where the server says
	RequestID string // names an internal error (500) in the server's log
	// Used and Max are the counts of a full store (507 quota_exceeded); nil
	// in every other answer.
	Used, Max *int
	// Body is everything the server sent: the decoded JSON, or the text of an
	// answer that is not JSON.
	Body any
}

func (e *Error) Error() string { return fmt.Sprintf("%d: %s", e.Status, e.Message) }

// ConnectionError says the server could not be reached, did not answer in
// time, or answered with something that is not HTTP. Err is the cause, so
// errors.Is finds context.DeadlineExceeded and context.Canceled in it.
type ConnectionError struct {
	Method string
	URL    string // without the query string
	Err    error
}

func (e *ConnectionError) Error() string {
	return fmt.Sprintf("%s %s: %v", e.Method, e.URL, e.Err)
}

func (e *ConnectionError) Unwrap() error { return e.Err }

// IsNotFound reports whether err is the server's 404: no such memory, gap,
// journal entry or archive.
func IsNotFound(err error) bool { return statusOf(err) == http.StatusNotFound }

// IsUnauthorized reports whether the server refused the token (401).
func IsUnauthorized(err error) bool { return statusOf(err) == http.StatusUnauthorized }

// IsReadOnly reports whether the server refused a change because its store is
// read-only: 403 with code read_only from the route itself, or the store's own
// refusal (409) from a route that only finds out while it works.
func IsReadOnly(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Code == "read_only" ||
		(e.Status == http.StatusConflict && strings.Contains(e.Message, "read-only"))
}

// IsQuotaExceeded reports whether the store is full (507 quota_exceeded);
// Used and Max of the *Error say by how much.
func IsQuotaExceeded(err error) bool {
	var e *Error
	return errors.As(err, &e) &&
		(e.Code == "quota_exceeded" || e.Status == http.StatusInsufficientStorage)
}

func statusOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return -1
}

// errorFrom builds the *Error for an error status from its decoded body.
func errorFrom(status int, payload any) *Error {
	e := &Error{Status: status, Message: http.StatusText(status), Body: payload}
	if e.Message == "" {
		e.Message = fmt.Sprintf("HTTP %d", status)
	}
	body, ok := payload.(map[string]any)
	if !ok {
		return e
	}
	if msg, _ := body["error"].(string); msg != "" {
		e.Message = msg
	}
	e.Code, _ = body["code"].(string)
	e.Hint, _ = body["hint"].(string)
	e.RequestID, _ = body["request_id"].(string)
	e.Used, e.Max = count(body["used"]), count(body["max"])
	return e
}

func count(v any) *int {
	f, ok := v.(float64)
	if !ok {
		return nil
	}
	n := int(f)
	return &n
}
