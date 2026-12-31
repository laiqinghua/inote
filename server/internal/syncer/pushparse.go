package syncer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"inote/server/internal/store"
)

// InvalidJSONError reports a syntactically invalid push request body (HTTP 400
// invalid_request).
type InvalidJSONError struct {
	Err error
}

func (e *InvalidJSONError) Error() string { return "invalid JSON: " + e.Err.Error() }

// Unwrap exposes the underlying JSON error.
func (e *InvalidJSONError) Unwrap() error { return e.Err }

// ParsePushRequest decodes and validates an entire POST /sync/push request
// body. No operation may be applied unless this returns a nil error.
func ParsePushRequest(body []byte) ([]PushOp, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, &InvalidJSONError{Err: errors.New("empty request body")}
	}
	if trimmed[0] != '{' {
		return nil, &InvalidJSONError{Err: errors.New("request body must be a JSON object")}
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return nil, &InvalidJSONError{Err: err}
	}
	rawOps, ok := top["ops"]
	if !ok {
		return nil, &ValidationError{Field: "ops", Index: -1, Message: "ops is required"}
	}
	return parsePushOps(rawOps)
}

func parsePushOps(raw json.RawMessage) ([]PushOp, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || rawIsNull(trimmed) {
		return nil, &ValidationError{Field: "ops", Index: -1, Message: "ops must be an array"}
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, &ValidationError{Field: "ops", Index: -1, Message: "ops must be an array"}
	}
	if len(items) == 0 {
		return nil, &ValidationError{Field: "ops", Index: -1, Message: "ops must contain at least 1 operation"}
	}
	if len(items) > PushOpsMax {
		return nil, &ValidationError{Field: "ops", Index: -1, Message: fmt.Sprintf("ops must contain at most %d operations", PushOpsMax)}
	}

	ops := make([]PushOp, 0, len(items))
	seenOpIDs := make(map[string]int, len(items))
	seenNoteIDs := make(map[string]int, len(items))

	for i, item := range items {
		trimmedItem := bytes.TrimSpace(item)
		if len(trimmedItem) == 0 || trimmedItem[0] != '{' {
			return nil, &ValidationError{
				Field:   fmt.Sprintf("ops[%d]", i),
				Index:   i,
				Message: "operation must be an object",
			}
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(trimmedItem, &fields); err != nil {
			return nil, &ValidationError{
				Field:   fmt.Sprintf("ops[%d]", i),
				Index:   i,
				Message: "operation must be an object",
			}
		}

		opIDRaw, verr := requiredStringField(fields, i, "op_id")
		if verr != nil {
			return nil, verr
		}
		opID, err := store.NormalizeUUID(opIDRaw)
		if err != nil {
			return nil, &ValidationError{Field: opFieldPath(i, "op_id"), Index: i, Message: "op_id must be a valid UUID"}
		}

		noteIDRaw, verr := requiredStringField(fields, i, "note_id")
		if verr != nil {
			return nil, verr
		}
		noteID, err := store.NormalizeUUID(noteIDRaw)
		if err != nil {
			return nil, &ValidationError{Field: opFieldPath(i, "note_id"), Index: i, Message: "note_id must be a valid UUID"}
		}

		baseRevision, verr := requiredIntField(fields, i, "base_revision")
		if verr != nil {
			return nil, verr
		}
		if baseRevision < 0 {
			return nil, &ValidationError{Field: opFieldPath(i, "base_revision"), Index: i, Message: "base_revision must be >= 0"}
		}

		deleted, verr := requiredBoolField(fields, i, "deleted")
		if verr != nil {
			return nil, verr
		}
		if baseRevision == 0 && deleted {
			return nil, &ValidationError{
				Field:   opFieldPath(i, "deleted"),
				Index:   i,
				Message: "deleted must be false when base_revision is 0",
			}
		}

		op := PushOp{
			OpID:         opID,
			NoteID:       noteID,
			BaseRevision: baseRevision,
			Deleted:      deleted,
			Fields:       store.EmptyFields(),
		}

		if !deleted {
			title, verr := requiredStringField(fields, i, "title")
			if verr != nil {
				return nil, verr
			}
			body, verr := requiredStringField(fields, i, "body")
			if verr != nil {
				return nil, verr
			}
			folder, verr := requiredStringField(fields, i, "folder")
			if verr != nil {
				return nil, verr
			}
			tags, verr := requiredStringSliceField(fields, i, "tags")
			if verr != nil {
				return nil, verr
			}
			normalized, err := store.NormalizeFields(title, body, folder, tags)
			if err != nil {
				var fe *store.FieldError
				if errors.As(err, &fe) {
					return nil, &ValidationError{Field: opFieldPath(i, fe.Field), Index: i, Message: fe.Message}
				}
				return nil, &ValidationError{Field: fmt.Sprintf("ops[%d]", i), Index: i, Message: err.Error()}
			}
			op.Fields = normalized
		}

		if _, dup := seenOpIDs[op.OpID]; dup {
			return nil, &ValidationError{Field: opFieldPath(i, "op_id"), Index: i, Message: "duplicate op_id in request"}
		}
		if _, dup := seenNoteIDs[op.NoteID]; dup {
			return nil, &ValidationError{Field: opFieldPath(i, "note_id"), Index: i, Message: "duplicate note_id in request"}
		}
		seenOpIDs[op.OpID] = i
		seenNoteIDs[op.NoteID] = i

		ops = append(ops, op)
	}

	return ops, nil
}

func opFieldPath(index int, name string) string {
	return fmt.Sprintf("ops[%d].%s", index, name)
}

func rawIsNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func requiredStringField(fields map[string]json.RawMessage, index int, name string) (string, *ValidationError) {
	raw, ok := fields[name]
	if !ok || rawIsNull(raw) {
		return "", &ValidationError{Field: opFieldPath(index, name), Index: index, Message: name + " is required"}
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", &ValidationError{Field: opFieldPath(index, name), Index: index, Message: name + " must be a string"}
	}
	return v, nil
}

func requiredIntField(fields map[string]json.RawMessage, index int, name string) (int64, *ValidationError) {
	raw, ok := fields[name]
	if !ok || rawIsNull(raw) {
		return 0, &ValidationError{Field: opFieldPath(index, name), Index: index, Message: name + " is required"}
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, &ValidationError{Field: opFieldPath(index, name), Index: index, Message: name + " must be an integer"}
	}
	return v, nil
}

func requiredBoolField(fields map[string]json.RawMessage, index int, name string) (bool, *ValidationError) {
	raw, ok := fields[name]
	if !ok || rawIsNull(raw) {
		return false, &ValidationError{Field: opFieldPath(index, name), Index: index, Message: name + " is required"}
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return false, &ValidationError{Field: opFieldPath(index, name), Index: index, Message: name + " must be a boolean"}
	}
	return v, nil
}

func requiredStringSliceField(fields map[string]json.RawMessage, index int, name string) ([]string, *ValidationError) {
	raw, ok := fields[name]
	if !ok || rawIsNull(raw) {
		return nil, &ValidationError{Field: opFieldPath(index, name), Index: index, Message: name + " is required"}
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, &ValidationError{Field: opFieldPath(index, name), Index: index, Message: name + " must be an array of strings"}
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		if rawIsNull(it) {
			return nil, &ValidationError{Field: opFieldPath(index, name), Index: index, Message: name + " must be an array of strings"}
		}
		var s string
		if err := json.Unmarshal(it, &s); err != nil {
			return nil, &ValidationError{Field: opFieldPath(index, name), Index: index, Message: name + " must be an array of strings"}
		}
		out = append(out, s)
	}
	return out, nil
}
