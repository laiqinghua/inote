#!/usr/bin/env bash
# End-to-end sync test: real Go server + two inote-cli clients (separate data
# dirs) covering first sync, incremental push/pull, offline conflict copy,
# and delete propagation.
#
# Usage: scripts/e2e.sh
# Requires: go, cargo/rustc (in ~/.cargo/bin or PATH), python3, curl.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export PATH="$HOME/.cargo/bin:$PATH"

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/inote-e2e.XXXXXX")"
SERVER_PID=""
SERVER_LOG="$TMP_DIR/server.log"
SERVER_BIN="$TMP_DIR/inote-server"
CLI_BIN="$TMP_DIR/inote-cli"
TOKEN="e2e-token-$$-secret"

cleanup() {
  local code=$?
  if [[ -n "$SERVER_PID" ]]; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  if [[ "${E2E_KEEP:-0}" == "1" ]]; then
    echo "kept temp dir: $TMP_DIR" >&2
  else
    rm -rf "$TMP_DIR"
  fi
  exit "$code"
}
trap cleanup EXIT INT TERM

log() { printf '[e2e] %s\n' "$*" >&2; }
fail() {
  printf '[e2e] FAIL: %s\n' "$*" >&2
  if [[ -f "$SERVER_LOG" ]]; then
    echo "--- server log (tail) ---" >&2
    tail -n 40 "$SERVER_LOG" >&2 || true
  fi
  exit 1
}

# JSON assertions via python3: assert_json <json> <python-expr using 'data'>.
assert_json() {
  local json="$1" expr="$2"
  python3 - "$json" "$expr" <<'PY' || fail "assertion failed: $expr (json: $json)"
import json, sys
data = json.loads(sys.argv[1])
if not eval(sys.argv[2], {"__builtins__": __builtins__}, {"data": data}):
    sys.exit(1)
PY
}

json_get() {
  python3 - "$1" "$2" <<'PY'
import json, sys
data = json.loads(sys.argv[1])
print(eval(sys.argv[2], {"__builtins__": __builtins__}, {"data": data}))
PY
}

free_port() {
  python3 - <<'PY'
import socket
s = socket.socket()
s.bind(("127.0.0.1", 0))
print(s.getsockname()[1])
s.close()
PY
}

log "building server and CLI"
(cd "$REPO_ROOT/server" && go build -o "$SERVER_BIN" ./cmd/inote-server)
(cd "$REPO_ROOT/desktop" && cargo build -q -p inote-cli)
cp "$REPO_ROOT/desktop/target/debug/inote-cli" "$CLI_BIN"

PORT="$(free_port)"
URL="http://127.0.0.1:$PORT"

log "starting server on $URL"
INOTE_ADDR="127.0.0.1:$PORT" \
INOTE_DATA_DIR="$TMP_DIR/server-data" \
INOTE_TOKEN="$TOKEN" \
INOTE_BACKUP_ON_START=false \
  "$SERVER_BIN" serve >"$SERVER_LOG" 2>&1 &
SERVER_PID=$!

for _ in $(seq 1 100); do
  if curl -fsS "$URL/healthz" >/dev/null 2>&1; then break; fi
  if ! kill -0 "$SERVER_PID" 2>/dev/null; then fail "server exited during startup"; fi
  sleep 0.1
done
curl -fsS "$URL/healthz" >/dev/null || fail "server did not become healthy"

A_DIR="$TMP_DIR/client-a"
B_DIR="$TMP_DIR/client-b"
cli_a() { "$CLI_BIN" --data-dir "$A_DIR" --server "$URL" --token "$TOKEN" "$@"; }
cli_b() { "$CLI_BIN" --data-dir "$B_DIR" --server "$URL" --token "$TOKEN" "$@"; }

# ---- 1. First sync on an empty server (S-01) --------------------------------
log "S-01 client A first sync (empty server)"
REPORT="$(cli_a sync-once)"
assert_json "$REPORT" 'data["complete"] and data["bootstrap_performed"] and data["cursor"] == 0 and data["pushed_ops"] == 0'

# ---- 2. Local create + push (S-03) -------------------------------------------
log "S-03 client A creates a note and pushes"
NOTE_JSON="$(cli_a notes create --title '共享笔记' --body $'第一行 中文\n\n第二行 markdown' --folder 'work/项目A' --tag rust --tag '#笔记')"
A_NOTE_ID="$(json_get "$NOTE_JSON" 'data["id"]')"
[[ -n "$A_NOTE_ID" ]] || fail "missing created note id"
REPORT="$(cli_a sync-once)"
assert_json "$REPORT" "data['complete'] and data['push_applied'] == 1 and data['push_conflicts'] == 0 and data['pending_outbox'] == 0"

# Server REST check (Bearer auth).
SERVER_NOTE="$(curl -fsS "$URL/api/v1/notes/$A_NOTE_ID" -H "Authorization: Bearer $TOKEN")"
assert_json "$SERVER_NOTE" "data['title'] == '共享笔记' and data['folder'] == 'work/项目A' and data['tags'] == ['rust', '笔记'] and data['revision'] == 1 and data['deleted'] is False"

# ---- 3. Second client bootstrap (S-02) --------------------------------------
log "S-02 client B first sync receives A's note"
REPORT="$(cli_b sync-once)"
assert_json "$REPORT" "data['complete'] and data['bootstrap_performed'] and data['bootstrap_applied'] == 1"
LIST_B="$(cli_b notes list)"
assert_json "$LIST_B" "len(data) == 1 and data[0]['id'] == '$A_NOTE_ID' and data[0]['body'].startswith('第一行 中文')"

# ---- 4. Edit + incremental pull (S-03 / S-05) -------------=----------------
log "incremental pull: A edits, B pulls cleanly"
UPDATED="$(cli_a notes update "$A_NOTE_ID" --title '共享笔记 v2' --body 'A 的第二版内容')"
REPORT="$(cli_a sync-once)"
assert_json "$REPORT" "data['complete'] and data['push_applied'] == 1 and data['push_conflicts'] == 0"
REPORT="$(cli_b sync-once)"
assert_json "$REPORT" "data['complete'] and data['pushed_ops'] == 0 and data['copies_created'] == 0"
NOTE_B="$(cli_b notes get "$A_NOTE_ID")"
assert_json "$NOTE_B" "data['title'] == '共享笔记 v2' and data['body'] == 'A 的第二版内容' and data['revision'] == 2"

# ---- 5. Offline conflict → conflict copy (S-06 / S-07) ----------------------
log "offline conflict: both edit, A pushes first, B creates a conflict copy"
cli_a notes update "$A_NOTE_ID" --title '共享笔记 v2' --body 'A 离线编辑' >/dev/null
cli_b notes update "$A_NOTE_ID" --title '共享笔记 v2' --body 'B 离线编辑 冲突内容' >/dev/null
REPORT="$(cli_a sync-once)"
assert_json "$REPORT" "data['complete'] and data['push_applied'] == 1 and data['push_conflicts'] == 0"
REPORT="$(cli_b sync-once)"
assert_json "$REPORT" "data['complete'] and data['copies_created'] >= 1 and data['pending_outbox'] == 0"

LIST_B="$(cli_b notes list)"
assert_json "$LIST_B" "len(data) == 2"
COPY_B_ID="$(json_get "$LIST_B" "[n['id'] for n in data if n['id'] != '$A_NOTE_ID'][0]")"
COPY_B_TITLE="$(json_get "$LIST_B" "[n['title'] for n in data if n['id'] != '$A_NOTE_ID'][0]")"
COPY_B_BODY="$(json_get "$LIST_B" "[n['body'] for n in data if n['id'] != '$A_NOTE_ID'][0]")"
[[ "$COPY_B_TITLE" == 共享笔记\ v2（冲突副本\ * ]] || fail "unexpected conflict copy title: $COPY_B_TITLE"
[[ "$COPY_B_BODY" == "B 离线编辑 冲突内容" ]] || fail "conflict body lost: $COPY_B_BODY"

ORIG_B="$(cli_b notes get "$A_NOTE_ID")"
assert_json "$ORIG_B" "data['body'] == 'A 离线编辑'"

# Server converged: original has A's edit, copy exists with B's edit.
SERVER_ORIG="$(curl -fsS "$URL/api/v1/notes/$A_NOTE_ID" -H "Authorization: Bearer $TOKEN")"
assert_json "$SERVER_ORIG" "data['body'] == 'A 离线编辑' and data['revision'] == 3"
SERVER_COPY="$(curl -fsS "$URL/api/v1/notes/$COPY_B_ID" -H "Authorization: Bearer $TOKEN")"
assert_json "$SERVER_COPY" "data['body'] == 'B 离线编辑 冲突内容' and data['revision'] == 1 and data['deleted'] is False"

# A pulls the conflict copy; both clients converge on two live notes.
REPORT="$(cli_a sync-once)"
assert_json "$REPORT" "data['complete'] and data['pulled_changes'] >= 1 and data['copies_created'] == 0"
LIST_A="$(cli_a notes list)"
assert_json "$LIST_A" "len(data) == 2 and '$COPY_B_ID' in [n['id'] for n in data]"

# Extra sync cycles are quiet (no duplicate copies).
REPORT="$(cli_b sync-once)"
assert_json "$REPORT" "data['complete'] and data['copies_created'] == 0 and data['pushed_ops'] == 0"
LIST_B="$(cli_b notes list)"
assert_json "$LIST_B" "len(data) == 2"

# ---- 6. Delete propagation (S-08) -------------------------------------------
log "delete propagation: A deletes the copy, B removes it locally"
cli_a notes delete "$COPY_B_ID" >/dev/null
REPORT="$(cli_a sync-once)"
assert_json "$REPORT" "data['complete'] and data['push_applied'] == 1 and data['copies_created'] == 0"
# Tombstones are only exposed through the sync change log (REST GET is 404).
PULL="$(curl -fsS "$URL/api/v1/sync/pull?cursor=0&limit=500" -H "Authorization: Bearer $TOKEN")"
assert_json "$PULL" "([c['note'] for c in data['changes'] if c['note']['id'] == '$COPY_B_ID'][-1]['deleted'] is True) and ([c['note'] for c in data['changes'] if c['note']['id'] == '$COPY_B_ID'][-1]['title'] == '') and ([c['note'] for c in data['changes'] if c['note']['id'] == '$COPY_B_ID'][-1]['body'] == '')"

REPORT="$(cli_b sync-once)"
assert_json "$REPORT" "data['complete'] and data['pushed_ops'] == 0 and data['copies_created'] == 0"
LIST_B="$(cli_b notes list)"
assert_json "$LIST_B" "len(data) == 1 and data[0]['id'] == '$A_NOTE_ID'"

# ---- 7. Status + web assets ------------------------------------------------
log "status output and embedded Web editor"
STATUS_A="$(cli_a show-status)"
assert_json "$STATUS_A" "data['sync']['pending_outbox'] == 0 and data['sync']['live_notes'] == 1 and data['sync']['needs_bootstrap'] is False"
[[ "$STATUS_A" != *"$TOKEN"* ]] || fail "token leaked in show-status output"
curl -fsS "$URL/" | grep -q 'id="app"' || fail "embedded Web editor index missing"

# ---- 8. Auth failure keeps outbox (S-19) -----------------------------------
log "401 stops sync and keeps local data"
"$CLI_BIN" --data-dir "$B_DIR" --server "$URL" --token wrong-token notes create --title '待推送' --body 'offline work' >/dev/null
set +e
OUT="$("$CLI_BIN" --data-dir "$B_DIR" --server "$URL" --token wrong-token sync-once 2>&1)"
CODE=$?
set -e
[[ $CODE -ne 0 ]] || fail "sync with wrong token should fail"
[[ "$OUT" == *"authentication failed"* || "$OUT" == *"unauthorized"* || "$OUT" == *"401"* ]] || fail "unexpected auth error output: $OUT"
STATUS_B="$(cli_b show-status)"
assert_json "$STATUS_B" "data['sync']['pending_outbox'] == 1"
# Retry with the right token pushes the pending note.
REPORT="$(cli_b sync-once)"
assert_json "$REPORT" "data['complete'] and data['push_applied'] == 1 and data['pending_outbox'] == 0"
STATUS_B="$(cli_b show-status)"
assert_json "$STATUS_B" "data['sync']['live_notes'] == 2"

log "PASS: all E2E scenarios succeeded"
