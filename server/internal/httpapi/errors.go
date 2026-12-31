package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"inote/server/internal/store"
)

// Error codes from docs/api.md §3.1.
const (
	codeInvalidRequest   = "invalid_request"
	codeValidationFailed = "validation_failed"
	codeUnauthorized     = "unauthorized"
	codeForbidden        = "forbidden"
	codeNotFound         = "not_found"
	codeMethodNotAllowed = "method_not_allowed"
	codeConflict         = "conflict"
	codeCursorInvalid    = "cursor_invalid"
	codeCursorExpired    = "cursor_expired"
	codePayloadTooLarge  = "payload_too_large"
	codeRateLimited      = "rate_limited"
	codeInternalError    = "internal_error"
	codeServiceUnavail   = "service_unavailable"
	codeBackupDisabled   = "backup_disabled"
	codeBackupInProgress = "backup_in_progress"
)

type errorBody struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

// conflictEnvelope is the unified error envelope plus the current server note
// for REST base_revision conflicts.
type conflictEnvelope struct {
	Error   errorBody   `json:"error"`
	Current *store.Note `json:"current"`
}

// writeJSON writes v as JSON with the given status code.
func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":"internal_error","message":"failed to encode response"}}` + "\n"))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// writeError writes the unified error envelope.
func writeError(w http.ResponseWriter, status int, code, message string, details map[string]any) {
	writeJSON(w, status, errorEnvelope{Error: errorBody{
		Code:    code,
		Message: message,
		Details: details,
	}})
}

// writeConflict writes a 409 conflict REST envelope carrying the current note.
func writeConflict(w http.ResponseWriter, message string, current *store.Note) {
	writeJSON(w, http.StatusConflict, conflictEnvelope{
		Error:   errorBody{Code: codeConflict, Message: message},
		Current: current,
	})
}

// readBodyLimited reads the request body up to limit bytes. On failure it
// writes the appropriate error response and returns nil, false.
func readBodyLimited(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, codePayloadTooLarge,
				fmt.Sprintf("request body exceeds %d bytes", limit), nil)
		} else {
			writeError(w, http.StatusBadRequest, codeInvalidRequest, "failed to read request body", nil)
		}
		return nil, false
	}
	return data, true
}

// decodeJSONObject decodes a request body into raw JSON fields. Malformed JSON,
// trailing garbage and non-object top-level values produce 400 invalid_request.
func decodeJSONObject(w http.ResponseWriter, r *http.Request, limit int64) (map[string]json.RawMessage, bool) {
	data, ok := readBodyLimited(w, r, limit)
	if !ok {
		return nil, false
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		writeError(w, http.StatusBadRequest, codeInvalidRequest, "request body must be a JSON object", nil)
		return nil, false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		writeError(w, http.StatusBadRequest, codeInvalidRequest, "malformed JSON request body", nil)
		return nil, false
	}
	return fields, true
}

// fieldError is a request field validation failure.
type fieldError struct {
	Field   string
	Message string
}

func (e *fieldError) write(w http.ResponseWriter) {
	writeError(w, http.StatusBadRequest, codeValidationFailed, e.Message, map[string]any{"field": e.Field})
}

func jsonIsNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// parseStringField extracts a string field. Missing (or null) optional fields
// return the zero value; missing required fields are reported as "is required".
func parseStringField(fields map[string]json.RawMessage, name string, required bool) (string, *fieldError) {
	raw, ok := fields[name]
	if !ok || jsonIsNull(raw) {
		if required {
			return "", &fieldError{Field: name, Message: name + " is required"}
		}
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", &fieldError{Field: name, Message: name + " must be a string"}
	}
	return s, nil
}

// parseStringSliceField extracts a string array field.
func parseStringSliceField(fields map[string]json.RawMessage, name string, required bool) ([]string, *fieldError) {
	raw, ok := fields[name]
	if !ok || jsonIsNull(raw) {
		if required {
			return nil, &fieldError{Field: name, Message: name + " is required"}
		}
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, &fieldError{Field: name, Message: name + " must be an array of strings"}
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if jsonIsNull(item) {
			return nil, &fieldError{Field: name, Message: name + " must be an array of strings"}
		}
		var s string
		if err := json.Unmarshal(item, &s); err != nil {
			return nil, &fieldError{Field: name, Message: name + " must be an array of strings"}
		}
		out = append(out, s)
	}
	return out, nil
}

// parseInt64Field extracts an integer field.
func parseInt64Field(fields map[string]json.RawMessage, name string, required bool) (int64, bool, *fieldError) {
	raw, ok := fields[name]
	if !ok || jsonIsNull(raw) {
		if required {
			return 0, false, &fieldError{Field: name, Message: name + " is required"}
		}
		return 0, false, nil
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, false, &fieldError{Field: name, Message: name + " must be an integer"}
	}
	return n, true, nil
}
