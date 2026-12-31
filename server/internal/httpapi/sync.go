package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"inote/server/internal/syncer"
)

func (s *Server) handleSyncBootstrap(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	resp, err := s.syncer.Bootstrap(r.Context())
	if err != nil {
		s.logInternalError(r, err)
		writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSyncPull(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	query := r.URL.Query()

	cursor := int64(0)
	if rawValues, ok := query["cursor"]; ok && len(rawValues) > 0 && strings.TrimSpace(rawValues[0]) != "" {
		raw := strings.TrimSpace(rawValues[0])
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			(&fieldError{Field: "cursor", Message: "cursor must be an integer"}).write(w)
			return
		}
		if n < 0 {
			(&fieldError{Field: "cursor", Message: "cursor must be >= 0"}).write(w)
			return
		}
		cursor = n
	}

	limit, ferr := parseQueryInt(r, "limit", syncer.PullLimitDefault, syncer.PullLimitMin, syncer.PullLimitMax)
	if ferr != nil {
		ferr.write(w)
		return
	}

	resp, err := s.syncer.Pull(r.Context(), cursor, limit)
	if err != nil {
		s.writeSyncError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSyncPush(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	data, ok := readBodyLimited(w, r, pushRequestBodyLimit)
	if !ok {
		return
	}

	ops, err := syncer.ParsePushRequest(data)
	if err != nil {
		var inv *syncer.InvalidJSONError
		if errors.As(err, &inv) {
			writeError(w, http.StatusBadRequest, codeInvalidRequest, "malformed JSON request body", nil)
			return
		}
		s.writeSyncError(w, r, err)
		return
	}

	resp, err := s.syncer.Push(r.Context(), ops)
	if err != nil {
		s.writeSyncError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) writeSyncError(w http.ResponseWriter, r *http.Request, err error) {
	var verr *syncer.ValidationError
	if errors.As(err, &verr) {
		writeSyncValidationError(w, verr)
		return
	}
	var curInvalid *syncer.CursorInvalidError
	if errors.As(err, &curInvalid) {
		writeError(w, http.StatusConflict, codeCursorInvalid, "cursor is ahead of server latest_seq",
			map[string]any{"latest_seq": curInvalid.LatestSeq})
		return
	}
	var curExpired *syncer.CursorExpiredError
	if errors.As(err, &curExpired) {
		writeError(w, http.StatusGone, codeCursorExpired, "cursor is older than retained change log",
			map[string]any{"latest_seq": curExpired.LatestSeq})
		return
	}
	s.logInternalError(r, err)
	writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
}

func writeSyncValidationError(w http.ResponseWriter, verr *syncer.ValidationError) {
	var details map[string]any
	if verr.Field != "" || verr.HasIndex() {
		details = map[string]any{}
		if verr.Field != "" {
			details["field"] = verr.Field
		}
		if verr.HasIndex() {
			details["index"] = verr.Index
		}
	}
	writeError(w, http.StatusBadRequest, codeValidationFailed, verr.Message, details)
}
