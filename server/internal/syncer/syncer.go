// Package syncer implements the server side of the sync protocol: bootstrap
// snapshots, incremental pulls and idempotent batch pushes.
package syncer

import (
	"context"
	"encoding/json"
	"fmt"

	"inote/server/internal/clock"
	"inote/server/internal/store"
)

// Protocol limits from docs/api.md §1.2.
const (
	PushOpsMax       = 100
	PullLimitDefault = 100
	PullLimitMin     = 1
	PullLimitMax     = 500
)

// ValidationError describes a request validation failure. Index is -1 when the
// error is not tied to a specific push op.
type ValidationError struct {
	Field   string
	Index   int
	Message string
}

func (e *ValidationError) Error() string {
	if e.Field == "" {
		return e.Message
	}
	return e.Field + ": " + e.Message
}

// HasIndex reports whether the error refers to a specific op index.
func (e *ValidationError) HasIndex() bool { return e.Index >= 0 }

// CursorInvalidError is returned by Pull when cursor > latest_seq (HTTP 409
// cursor_invalid).
type CursorInvalidError struct {
	LatestSeq int64
}

func (e *CursorInvalidError) Error() string {
	return fmt.Sprintf("cursor is ahead of server latest_seq %d", e.LatestSeq)
}

// CursorExpiredError is reserved for future change-log compaction (HTTP 410
// cursor_expired); it is never returned in the MVP.
type CursorExpiredError struct {
	LatestSeq int64
}

func (e *CursorExpiredError) Error() string {
	return fmt.Sprintf("cursor is older than retained change log (latest_seq %d)", e.LatestSeq)
}

// Syncer orchestrates sync operations over the store.
type Syncer struct {
	store *store.Store
	clock clock.Clock
}

// New creates a Syncer.
func New(st *store.Store, clk clock.Clock) *Syncer {
	if clk == nil {
		clk = clock.System{}
	}
	return &Syncer{store: st, clock: clk}
}

func (s *Syncer) nowString() string {
	return store.FormatTime(s.clock.Now())
}

// BootstrapResponse is the payload of GET /api/v1/sync/bootstrap.
type BootstrapResponse struct {
	Cursor     int64        `json:"cursor"`
	ServerTime string       `json:"server_time"`
	Notes      []store.Note `json:"notes"`
}

// Bootstrap returns a consistent snapshot of all live notes and the change
// cursor at snapshot time.
func (s *Syncer) Bootstrap(ctx context.Context) (*BootstrapResponse, error) {
	snap, err := s.store.SnapshotLive(ctx)
	if err != nil {
		return nil, err
	}
	notes := snap.Notes
	if notes == nil {
		notes = []store.Note{}
	}
	return &BootstrapResponse{
		Cursor:     snap.LatestSeq,
		ServerTime: s.nowString(),
		Notes:      notes,
	}, nil
}

// Change is one entry in a pull response.
type Change struct {
	Seq  int64      `json:"seq"`
	Note store.Note `json:"note"`
}

// PullResponse is the payload of GET /api/v1/sync/pull.
type PullResponse struct {
	Changes    []Change `json:"changes"`
	NextCursor int64    `json:"next_cursor"`
	HasMore    bool     `json:"has_more"`
	LatestSeq  int64    `json:"latest_seq"`
	ServerTime string   `json:"server_time"`
}

// Pull returns up to limit changes with seq > cursor in ascending order.
func (s *Syncer) Pull(ctx context.Context, cursor int64, limit int) (*PullResponse, error) {
	if cursor < 0 {
		return nil, &ValidationError{Field: "cursor", Index: -1, Message: "cursor must be >= 0"}
	}
	if limit < PullLimitMin || limit > PullLimitMax {
		return nil, &ValidationError{Field: "limit", Index: -1, Message: fmt.Sprintf("limit must be between %d and %d", PullLimitMin, PullLimitMax)}
	}

	page, err := s.store.ListChanges(ctx, cursor, limit)
	if err != nil {
		return nil, err
	}
	if cursor > page.LatestSeq {
		return nil, &CursorInvalidError{LatestSeq: page.LatestSeq}
	}

	changes := make([]Change, 0, len(page.Changes))
	for _, rec := range page.Changes {
		changes = append(changes, Change{Seq: rec.Seq, Note: rec.Note})
	}
	nextCursor := cursor
	if len(changes) > 0 {
		nextCursor = changes[len(changes)-1].Seq
	}
	return &PullResponse{
		Changes:    changes,
		NextCursor: nextCursor,
		HasMore:    page.HasMore,
		LatestSeq:  page.LatestSeq,
		ServerTime: s.nowString(),
	}, nil
}

// PushOp is a validated and normalized push operation.
type PushOp struct {
	OpID         string
	NoteID       string
	BaseRevision int64
	Deleted      bool
	Fields       store.Fields
}

// Push result statuses (only applied and conflict exist).
const (
	StatusApplied  = "applied"
	StatusConflict = "conflict"
)

// PushResult is the per-op result of a push.
type PushResult struct {
	OpID   string      `json:"op_id"`
	NoteID string      `json:"note_id"`
	Status string      `json:"status"`
	Note   *store.Note `json:"note"`
}

// PushResponse is the payload of POST /api/v1/sync/push.
type PushResponse struct {
	Results    []PushResult `json:"results"`
	LatestSeq  int64        `json:"latest_seq"`
	ServerTime string       `json:"server_time"`
}

// Push applies validated ops in order, each in its own transaction. Results
// align 1:1 with ops. Duplicate op_ids return the stored original result.
func (s *Syncer) Push(ctx context.Context, ops []PushOp) (*PushResponse, error) {
	if len(ops) == 0 {
		return nil, &ValidationError{Field: "ops", Index: -1, Message: "ops must contain at least 1 operation"}
	}
	if len(ops) > PushOpsMax {
		return nil, &ValidationError{Field: "ops", Index: -1, Message: fmt.Sprintf("ops must contain at most %d operations", PushOpsMax)}
	}

	results := make([]PushResult, 0, len(ops))
	for _, op := range ops {
		var res PushResult
		err := s.store.WriteTx(ctx, func(tx *store.Tx) error {
			rec, found, err := tx.GetSyncOp(ctx, op.OpID)
			if err != nil {
				return err
			}
			if found {
				if err := json.Unmarshal(rec.Response, &res); err != nil {
					return fmt.Errorf("decode cached sync op result: %w", err)
				}
				return nil
			}

			m := store.Mutation{
				ID:           op.NoteID,
				BaseRevision: op.BaseRevision,
			}
			switch {
			case op.Deleted:
				m.Kind = store.MutationDelete
			case op.BaseRevision == 0:
				m.Kind = store.MutationCreate
				m.Fields = op.Fields
			default:
				m.Kind = store.MutationUpdate
				m.Fields = op.Fields
			}

			mr, err := tx.ApplyMutation(ctx, m)
			if err != nil {
				return err
			}

			res = PushResult{OpID: op.OpID, NoteID: op.NoteID}
			switch mr.Status {
			case store.MutationApplied, store.MutationNoop:
				res.Status = StatusApplied
				res.Note = mr.Note
			case store.MutationConflict:
				res.Status = StatusConflict
				res.Note = mr.Note
			case store.MutationNotFound:
				if m.Kind == store.MutationCreate {
					return fmt.Errorf("create mutation for %s unexpectedly reported not_found", op.NoteID)
				}
				res.Status = StatusConflict
				res.Note = nil
			default:
				return fmt.Errorf("unexpected mutation status %q", mr.Status)
			}

			payload, err := json.Marshal(res)
			if err != nil {
				return fmt.Errorf("encode sync op result: %w", err)
			}
			return tx.PutSyncOp(ctx, op.OpID, op.NoteID, payload)
		})
		if err != nil {
			return nil, err
		}
		results = append(results, res)
	}

	latestSeq, err := s.store.LatestSeq(ctx)
	if err != nil {
		return nil, err
	}
	return &PushResponse{
		Results:    results,
		LatestSeq:  latestSeq,
		ServerTime: s.nowString(),
	}, nil
}
