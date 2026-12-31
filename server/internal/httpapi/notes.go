package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"inote/server/internal/store"
)

const maxInt = int(^uint(0) >> 1)

type listNotesResponse struct {
	Items  []store.Note `json:"items"`
	Total  int          `json:"total"`
	Limit  int          `json:"limit"`
	Offset int          `json:"offset"`
}

func (s *Server) handleListNotes(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	query := r.URL.Query()

	limit, ferr := parseQueryInt(r, "limit", listLimitDefault, 1, listLimitMax)
	if ferr != nil {
		ferr.write(w)
		return
	}
	offset, ferr := parseQueryInt(r, "offset", 0, 0, maxInt)
	if ferr != nil {
		ferr.write(w)
		return
	}

	params := store.ListParams{
		Query:  query.Get("q"),
		Limit:  limit,
		Offset: offset,
	}
	if query.Has("folder") {
		folder := query.Get("folder")
		params.Folder = &folder
	}
	if query.Has("tag") {
		tag := query.Get("tag")
		params.Tag = &tag
	}

	items, total, err := s.store.ListNotes(r.Context(), params)
	if err != nil {
		s.logInternalError(r, err)
		writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
		return
	}
	if items == nil {
		items = []store.Note{}
	}
	writeJSON(w, http.StatusOK, listNotesResponse{
		Items:  items,
		Total:  total,
		Limit:  limit,
		Offset: offset,
	})
}

// writeFieldError maps a store.FieldError to a 400 validation_failed response.
// It returns true when the error was written.
func writeFieldError(w http.ResponseWriter, err error) bool {
	var fe *store.FieldError
	if errors.As(err, &fe) {
		(&fieldError{Field: fe.Field, Message: fe.Message}).write(w)
		return true
	}
	return false
}

func (s *Server) handleCreateNote(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	fields, ok := decodeJSONObject(w, r, noteRequestBodyLimit)
	if !ok {
		return
	}

	title, ferr := parseStringField(fields, "title", false)
	if ferr != nil {
		ferr.write(w)
		return
	}
	body, ferr := parseStringField(fields, "body", false)
	if ferr != nil {
		ferr.write(w)
		return
	}
	folder, ferr := parseStringField(fields, "folder", false)
	if ferr != nil {
		ferr.write(w)
		return
	}
	tags, ferr := parseStringSliceField(fields, "tags", false)
	if ferr != nil {
		ferr.write(w)
		return
	}
	normalized, err := store.NormalizeFields(title, body, folder, tags)
	if err != nil {
		if writeFieldError(w, err) {
			return
		}
		s.logInternalError(r, err)
		writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
		return
	}

	// The client-supplied id (if any) is ignored; generate a fresh UUID v7.
	for attempt := 0; attempt < 3; attempt++ {
		id, err := store.NewNoteID()
		if err != nil {
			s.logInternalError(r, err)
			writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
			return
		}
		res, err := s.store.ApplyMutation(r.Context(), store.Mutation{
			Kind:         store.MutationCreate,
			ID:           id,
			BaseRevision: 0,
			Fields:       normalized,
		})
		if err != nil {
			if writeFieldError(w, err) {
				return
			}
			s.logInternalError(r, err)
			writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
			return
		}
		if res.Status == store.MutationApplied && res.Note != nil {
			w.Header().Set("Location", "/api/v1/notes/"+res.Note.ID)
			writeJSON(w, http.StatusCreated, res.Note)
			return
		}
		// Extremely unlikely UUID collision: retry with a fresh ID.
	}

	s.logger.Error("generate note id failed", "reason", "repeated uuid collision")
	writeError(w, http.StatusInternalServerError, codeInternalError, "could not allocate a unique note id", nil)
}

func (s *Server) handleGetNote(w http.ResponseWriter, r *http.Request, params map[string]string) {
	id, err := store.NormalizeUUID(params["id"])
	if err != nil {
		writeError(w, http.StatusNotFound, codeNotFound, "note not found", nil)
		return
	}
	note, found, err := s.store.GetNote(r.Context(), id)
	if err != nil {
		s.logInternalError(r, err)
		writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
		return
	}
	if !found || note.Deleted {
		writeError(w, http.StatusNotFound, codeNotFound, "note not found", nil)
		return
	}
	writeJSON(w, http.StatusOK, note)
}

func (s *Server) handleUpdateNote(w http.ResponseWriter, r *http.Request, params map[string]string) {
	fields, ok := decodeJSONObject(w, r, noteRequestBodyLimit)
	if !ok {
		return
	}

	title, ferr := parseStringField(fields, "title", true)
	if ferr != nil {
		ferr.write(w)
		return
	}
	body, ferr := parseStringField(fields, "body", true)
	if ferr != nil {
		ferr.write(w)
		return
	}
	folder, ferr := parseStringField(fields, "folder", true)
	if ferr != nil {
		ferr.write(w)
		return
	}
	tags, ferr := parseStringSliceField(fields, "tags", true)
	if ferr != nil {
		ferr.write(w)
		return
	}
	baseRevision, _, ferr := parseInt64Field(fields, "base_revision", true)
	if ferr != nil {
		ferr.write(w)
		return
	}
	if baseRevision < 1 {
		(&fieldError{Field: "base_revision", Message: "base_revision must be >= 1"}).write(w)
		return
	}

	normalized, err := store.NormalizeFields(title, body, folder, tags)
	if err != nil {
		if writeFieldError(w, err) {
			return
		}
		s.logInternalError(r, err)
		writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
		return
	}

	id, err := store.NormalizeUUID(params["id"])
	if err != nil {
		writeError(w, http.StatusNotFound, codeNotFound, "note not found", nil)
		return
	}

	res, err := s.store.ApplyMutation(r.Context(), store.Mutation{
		Kind:         store.MutationUpdate,
		ID:           id,
		BaseRevision: baseRevision,
		Fields:       normalized,
	})
	if err != nil {
		if writeFieldError(w, err) {
			return
		}
		s.logInternalError(r, err)
		writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
		return
	}

	switch res.Status {
	case store.MutationApplied, store.MutationNoop:
		writeJSON(w, http.StatusOK, res.Note)
	case store.MutationConflict:
		message := "note has been modified on the server"
		if res.Note != nil && res.Note.Deleted {
			message = "note has been deleted on the server"
		}
		writeConflict(w, message, res.Note)
	case store.MutationNotFound:
		writeError(w, http.StatusNotFound, codeNotFound, "note not found", nil)
	default:
		s.logger.Error("unexpected mutation status", "status", string(res.Status))
		writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
	}
}

func (s *Server) handleDeleteNote(w http.ResponseWriter, r *http.Request, params map[string]string) {
	rawBase := strings.TrimSpace(r.URL.Query().Get("base_revision"))
	if rawBase == "" {
		(&fieldError{Field: "base_revision", Message: "base_revision is required"}).write(w)
		return
	}
	baseRevision, err := strconv.ParseInt(rawBase, 10, 64)
	if err != nil {
		(&fieldError{Field: "base_revision", Message: "base_revision must be an integer"}).write(w)
		return
	}
	if baseRevision < 1 {
		(&fieldError{Field: "base_revision", Message: "base_revision must be >= 1"}).write(w)
		return
	}

	id, err := store.NormalizeUUID(params["id"])
	if err != nil {
		writeError(w, http.StatusNotFound, codeNotFound, "note not found", nil)
		return
	}

	res, err := s.store.ApplyMutation(r.Context(), store.Mutation{
		Kind:         store.MutationDelete,
		ID:           id,
		BaseRevision: baseRevision,
	})
	if err != nil {
		s.logInternalError(r, err)
		writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
		return
	}

	switch res.Status {
	case store.MutationApplied, store.MutationNoop:
		w.WriteHeader(http.StatusNoContent)
	case store.MutationConflict:
		writeConflict(w, "note has been modified on the server", res.Note)
	case store.MutationNotFound:
		writeError(w, http.StatusNotFound, codeNotFound, "note not found", nil)
	default:
		s.logger.Error("unexpected mutation status", "status", string(res.Status))
		writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
	}
}
