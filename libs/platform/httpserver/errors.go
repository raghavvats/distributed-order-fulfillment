package httpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// Error is an expected, client-visible failure with a stable code.
type Error struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}

func (e *Error) Error() string { return fmt.Sprintf("%d %s: %s", e.Status, e.Code, e.Message) }

func NewError(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

func (e *Error) WithDetails(d any) *Error {
	cp := *e
	cp.Details = d
	return &cp
}

func BadRequest(code, msg string) *Error { return NewError(http.StatusBadRequest, code, msg) }
func NotFound(code, msg string) *Error   { return NewError(http.StatusNotFound, code, msg) }
func Conflict(code, msg string) *Error   { return NewError(http.StatusConflict, code, msg) }
func Unprocessable(code, msg string) *Error {
	return NewError(http.StatusUnprocessableEntity, code, msg)
}

type errorEnvelope struct {
	Error *Error `json:"error"`
}

// WriteJSON writes v as a JSON response body.
func WriteJSON(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(v)
}

// WriteRaw writes an already-encoded JSON body.
func WriteRaw(w http.ResponseWriter, status int, body []byte) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, err := w.Write(body)
	return err
}

func writeError(w http.ResponseWriter, e *Error) {
	_ = WriteJSON(w, e.Status, errorEnvelope{Error: e})
}

// ErrorBody encodes e the same way error responses are written.
func ErrorBody(e *Error) []byte {
	b, _ := json.Marshal(errorEnvelope{Error: e})
	return b
}

// DecodeJSON reads a JSON request body into v, rejecting unknown fields.
func DecodeJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return BadRequest("invalid_json", err.Error())
	}
	return nil
}
