#!/usr/bin/env bash
# Restore drill against a real S3-compatible endpoint (MinIO, R2, AWS S3).
#
# Steps: build server -> start server with S3 backup enabled -> create notes
# via REST -> run a backup (CLI, synchronously) -> verify object listed ->
# stop server -> delete the data dir -> restore with --force -> start server
# on the restored DB -> verify notes match the pre-backup content ->
# verify backup API reports the run and S3 object is intact.
#
# Requirements:
#   - INOTE_S3_BUCKET set (plus region/endpoint/credentials or AWS default chain)
#   - optional: S3 compatible CLI (aws / mc) is NOT required; the script uses
#     inote-server itself to list/verify.
# Usage:
#   INOTE_S3_BUCKET=my-bucket [INOTE_S3_ENDPOINT=http://127.0.0.1:9000 INOTE_S3_PATH_STYLE=true \
#     INOTE_S3_ACCESS_KEY_ID=minioadmin INOTE_S3_SECRET_ACCESS_KEY=minioadmin] \
#     scripts/restore-drill.sh
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if [[ -z "${INOTE_S3_BUCKET:-}" ]]; then
  echo "[drill] INOTE_S3_BUCKET is not set; skipping S3 restore drill." >&2
  echo "[drill] Set the INOTE_S3_* variables documented in docs/deployment.md and re-run." >&2
  exit 2
fi

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/inote-drill.XXXXXX")"
SERVER_PID=""
SERVER_BIN="$TMP_DIR/inote-server"
TOKEN="drill-token-$$-secret"

cleanup() {
  local code=$?
  if [[ -n "$SERVER_PID" ]]; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  if [[ "${DRILL_KEEP:-0}" == "1" ]]; then
    echo "[drill] kept temp dir: $TMP_DIR" >&2
  else
    rm -rf "$TMP_DIR"
  fi
  exit "$code"
}
trap cleanup EXIT INT TERM

log() { printf '[drill] %s\n' "$*" >&2; }
fail() { printf '[drill] FAIL: %s\n' "$*" >&2; exit 1; }

free_port() {
  python3 - <<'PY'
import socket
s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()
PY
}

wait_health() {
  local url="$1"
  for _ in $(seq 1 100); do
    if curl -fsS "$url/healthz" >/dev/null 2>&1; then return 0; fi
    if [[ -n "$SERVER_PID" ]] && ! kill -0 "$SERVER_PID" 2>/dev/null; then return 1; fi
    sleep 0.1
  done
  return 1
}

stop_server() {
  if [[ -n "$SERVER_PID" ]]; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
    SERVER_PID=""
  fi
}

log "building server"
(cd "$REPO_ROOT/server" && go build -o "$SERVER_BIN" ./cmd/inote-server)

DATA_DIR="$TMP_DIR/data"
PORT="$(free_port)"
URL="http://127.0.0.1:$PORT"

start_server() {
  INOTE_ADDR="127.0.0.1:$PORT" \
  INOTE_DATA_DIR="$DATA_DIR" \
  INOTE_TOKEN="$TOKEN" \
  INOTE_BACKUP_ON_START=false \
    "$SERVER_BIN" serve >>"$TMP_DIR/server.log" 2>&1 &
  SERVER_PID=$!
  wait_health "$URL" || fail "server did not become healthy (see $TMP_DIR/server.log)"
}

log "starting server with S3 backup enabled"
start_server

create_note() {
  curl -fsS -X POST "$URL/api/v1/notes" \
    -H "Authorization: Bearer $TOKEN" \
    -H 'Content-Type: application/json' \
    -d "$1"
}

log "creating notes (including Chinese content and a deleted note)"
N1="$(create_note '{"title":"演练笔记一","body":"# 标题\n\n恢复演练正文 alpha","folder":"work/项目A","tags":["演练","rust"]}')"
N2="$(create_note '{"title":"演练笔记二","body":"第二篇 beta","folder":"","tags":[]}')"
N3="$(create_note '{"title":"即将删除","body":"will be deleted"}')"
N3_ID="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["id"])' "$N3")"
N1_ID="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["id"])' "$N1")"
N2_ID="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["id"])' "$N2")"
curl -fsS -X DELETE "$URL/api/v1/notes/$N3_ID?base_revision=1" -H "Authorization: Bearer $TOKEN" >/dev/null

BEFORE="$(curl -fsS "$URL/api/v1/notes?limit=200" -H "Authorization: Bearer $TOKEN")"
BEFORE_FINGERPRINT="$(python3 -c '
import json, sys, hashlib
d = json.loads(sys.argv[1])
rows = sorted((n["id"], n["title"], n["body"], n["folder"], tuple(n["tags"]), n["revision"]) for n in d["items"])
print(len(rows), hashlib.sha256(json.dumps(rows, ensure_ascii=False, sort_keys=True).encode()).hexdigest())
' "$BEFORE")"
log "before backup: $BEFORE_FINGERPRINT"

log "running backup via CLI (synchronous)"
BACKUP_OUT="$(INOTE_DATA_DIR="$DATA_DIR" INOTE_TOKEN="$TOKEN" "$SERVER_BIN" backup run 2>"$TMP_DIR/backup.err")" || {
  cat "$TMP_DIR/backup.err" >&2
  fail "backup run failed"
}
STATUS="$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print(d["status"])' "$BACKUP_OUT")"
OBJECT_KEY="$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print(d["object_key"])' "$BACKUP_OUT")"
SHA="$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print(d["sha256"])' "$BACKUP_OUT")"
[[ "$STATUS" == "succeeded" ]] || fail "backup status=$STATUS (output: $BACKUP_OUT)"
[[ -n "$OBJECT_KEY" ]] || fail "backup object_key is empty"
log "backup succeeded: $OBJECT_KEY (sha256 $SHA)"

log "verifying backup API reports the run"
curl -fsS "$URL/api/v1/backups?limit=5" -H "Authorization: Bearer $TOKEN" >"$TMP_DIR/backups.json"
python3 - "$TMP_DIR/backups.json" "$OBJECT_KEY" <<'PY' || fail "backup list does not contain the new run"
import json, sys
d = json.load(open(sys.argv[1]))
assert d["enabled"] is True, d
keys = [i.get("object_key") for i in d["items"]]
assert sys.argv[2] in keys, keys
PY

log "stopping server and removing the data directory"
stop_server
sleep 0.3
rm -rf "$DATA_DIR"
mkdir -p "$DATA_DIR"

log "restoring latest backup with --force"
RESTORE_OUT="$(INOTE_DATA_DIR="$DATA_DIR" INOTE_TOKEN="$TOKEN" "$SERVER_BIN" restore --from-s3 latest --to "$DATA_DIR/inote.db" --force 2>"$TMP_DIR/restore.err")" || {
  cat "$TMP_DIR/restore.err" >&2
  fail "restore failed"
}
echo "$RESTORE_OUT" >&2
python3 - "$RESTORE_OUT" "$OBJECT_KEY" "$SHA" <<'PY' || fail "restore summary mismatch"
import json, sys
d = json.loads(sys.argv[1])
assert d["ok"] is True, d
assert d["object_key"] == sys.argv[2], d
assert d["sha256"] == sys.argv[3], d
assert d["live_notes"] == 2, d
assert d["deleted_notes"] >= 1, d
PY

log "starting server on the restored database and comparing content"
start_server
AFTER="$(curl -fsS "$URL/api/v1/notes?limit=200" -H "Authorization: Bearer $TOKEN")"
AFTER_FINGERPRINT="$(python3 -c '
import json, sys, hashlib
d = json.loads(sys.argv[1])
rows = sorted((n["id"], n["title"], n["body"], n["folder"], tuple(n["tags"]), n["revision"]) for n in d["items"])
print(len(rows), hashlib.sha256(json.dumps(rows, ensure_ascii=False, sort_keys=True).encode()).hexdigest())
' "$AFTER")"
log "after restore: $AFTER_FINGERPRINT"
[[ "$BEFORE_FINGERPRINT" == "$AFTER_FINGERPRINT" ]] || fail "restored notes differ from pre-backup state"

log "verifying all expected ids are present"
python3 - "$AFTER" "$N1_ID" "$N2_ID" <<'PY' || fail "missing notes after restore"
import json, sys
d = json.loads(sys.argv[1])
ids = {n["id"] for n in d["items"]}
assert sys.argv[2] in ids and sys.argv[3] in ids, ids
PY

log "PASS: restore drill succeeded (backup $OBJECT_KEY)"
