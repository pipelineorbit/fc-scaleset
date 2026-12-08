package agentapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// Error codes. The agent stops its microVMs only on IdentityRevoked or
// RunSuperseded, never on a bare status code, which a proxy might send.
const (
	CodeIdentityRevoked    = "identity_revoked"
	CodeRunSuperseded      = "run_superseded"
	CodeReconnectRequired  = "reconnect_required"
	CodeVersionUnsupported = "version_unsupported"
	CodeJoinRefused        = "join_refused"
	CodeNameTaken          = "name_taken"
	CodeBadRequest         = "bad_request"
	CodeTooLarge           = "too_large"
	CodeTooManyRequests    = "too_many_requests"
	CodeUnavailable        = "unavailable"
)

// ErrorBody is the body of every error the controller sends.
type ErrorBody struct {
	Error   string `json:"error"`
	Message string `json:"message,omitempty"`
}

// Error is an answer other than 2xx.
type Error struct {
	Status int
	// Code is empty when the body had none, as from a proxy.
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("the controller answered %d %s", e.Status, http.StatusText(e.Status))
	}
	if e.Message != "" {
		return fmt.Sprintf("the controller answered %d %s: %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("the controller answered %d %s", e.Status, e.Code)
}

// HasCode reports whether err is an Error with this code.
func HasCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// Fatal reports whether err means the agent must stop its microVMs and exit
// rather than retry: its server was deleted, or a newer run took over.
func Fatal(err error) bool {
	return HasCode(err, CodeIdentityRevoked) || HasCode(err, CodeRunSuperseded)
}

// WriteError writes an error answer.
func WriteError(w http.ResponseWriter, status int, code, message string, retryAfter time.Duration) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((retryAfter+time.Second-1)/time.Second)))
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(ErrorBody{Error: code, Message: message})
}
