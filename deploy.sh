#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# SubRewind server - production deploy script (runs on the host directly, no Docker):
# builds the server, prepares the language-service runtime (Python venv + spaCy model),
# starts/stops the production instance as a background process, and health-checks it.
# Run ./deploy.sh --help for subcommands; no argument means restart.
#
# Supports macOS and Linux (WSL counts as Linux). Native Windows (including Git Bash)
# is not supported: process-management commands fail explicitly instead of a half-baked
# compatibility layer.
#
# Production is isolated from development (dev: 127.0.0.1:28744, data dir <repo>/data);
# both can run at the same time:
#   prod   0.0.0.0:37272    data dir follows the platform convention:
#         macOS  ~/Library/Application Support/SubRewind
#         Linux  ${XDG_DATA_HOME:-~/.local/share}/subrewind
#         (contains subrewind.db / secrets / tts-cache / logs)
#
# Requires: Go toolchain (build), curl; port probing prefers lsof (falls back to
# iproute2's ss when missing on Linux); Python 3.11 + uv and network access are only
# needed the first time to set up the venv / download dependencies and the model.
#
# Must stay compatible with macOS's bundled bash 3.2: no associative arrays, mapfile,
# ${var,,}, or other 4.x features.
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$REPO_DIR"

BIN="$REPO_DIR/subrewind"
PID_FILE="$REPO_DIR/subrewind.pid"

PLATFORM="$(uname -s)"

PROD_PORT=37272
PROD_ADDR="0.0.0.0:$PROD_PORT"
PROD_HEALTH_URL="http://127.0.0.1:$PROD_PORT/api/v1/system-info"
# Data dir follows the platform convention; unsupported platforms get a placeholder
# that is never used, since require_port_tool rejects them first.
case "$PLATFORM" in
  Darwin) PROD_DATA_DIR="$HOME/Library/Application Support/SubRewind" ;;
  Linux)  PROD_DATA_DIR="${XDG_DATA_HOME:-$HOME/.local/share}/subrewind" ;;
  *)      PROD_DATA_DIR="$HOME/Library/Application Support/SubRewind" ;;
esac
PROD_LOG_FILE="$PROD_DATA_DIR/logs/subrewind.log"
# The server takes only the directory from SUBREWIND_LOG_FILE and ignores its own
# file name: it writes one fixed name per day, logs/subrewind-<YYYY-MM-DD>.log
# (new file at the first write after midnight; the last 7 days are kept, older
# ones deleted at startup and at the day switch). PROD_LOG_FILE itself is never
# written to.
# Fallback log for nohup output: the server writes JSON logs to the daily files;
# stdout only carries output from things like a Go panic before logger init.
NOHUP_LOG="$PROD_DATA_DIR/logs/subrewind.nohup.log"
# Language-service (Python + spaCy) interpreter; prod and dev share the in-repo venv.
# Point at the venv's python instead of a bare python3: the system default may be a
# different version without spaCy. A venv contains platform-specific files; a broken
# or cross-platform-synced one is rebuilt wholesale by prepare_langservice.
LANG_PYTHON="$REPO_DIR/.venv/bin/python"

LS_DIR="$REPO_DIR/internal/languageservice"
MODEL_NAME="en_core_web_sm"
MODEL_VERSION="3.8.0"
MODEL_WHEEL="${MODEL_NAME}-${MODEL_VERSION}-py3-none-any.whl"
MODEL_URL="https://github.com/explosion/spacy-models/releases/download/${MODEL_NAME}-${MODEL_VERSION}/${MODEL_WHEEL}"
# Matches internal/languageservice/MODEL.md.
MODEL_SHA256="1932429db727d4bff3deed6b34cfc05df17794f4a52eeb26cf8928f7c1a0fb85"
# Wheel cache (.gitignore already excludes *.whl and build/); avoids re-downloading.
MODEL_CACHE_DIR="$REPO_DIR/build/spacy-model"

HEALTH_TIMEOUT=30
STOP_TIMEOUT=15

usage() {
  cat <<EOF
Usage: ./deploy.sh [build|start|stop|restart|status]
  build    compile ./subrewind and stage runtime files (server.py)
  start    build + check language-service env + start in background + health check
  stop     gracefully stop the production instance
  restart  stop + start (default when no argument is given)
  status   show process, listening port and health status

Production instance: $PROD_ADDR
Data dir: ${PROD_DATA_DIR} (platform-specific, see the file header)
Log files: ${PROD_DATA_DIR}/logs/subrewind-YYYY-MM-DD.log (one per day, 7 kept)
EOF
}

log()  { printf '[deploy] %s\n' "$*"; }
fail() { printf '[deploy] error: %s\n' "$*" >&2; exit 1; }

# Only server.py needs to sit next to the binary at runtime: a Python script must be
# exec'd as a file, while the OpenAPI contract is go:embed'ed into the binary
# (api/embed.go). The server looks up server.py next to the executable first; since
# the nohup background start must not depend on the current directory, stage an
# explicit copy next to the binary.
stage_runtime_files() {
  [ -f "$LS_DIR/server.py" ] || fail "missing $LS_DIR/server.py"
  cp "$LS_DIR/server.py" "$REPO_DIR/server.py"
}

cmd_build() {
  command -v go >/dev/null 2>&1 || fail "go not found; install the Go toolchain first"
  log "building cmd/subrewind -> $BIN"
  go build -o ./subrewind ./cmd/subrewind
  [ -x "$BIN" ] || fail "executable $BIN not found after build"
  stage_runtime_files
  log "build done: $BIN"
}

# Check more than "import spacy": server.py also runs spacy.load on the model at
# startup, so a missing model makes the subprocess exit 1 all the same.
langservice_ready() {
  [ -x "$LANG_PYTHON" ] || return 1
  "$LANG_PYTHON" -c "import spacy, $MODEL_NAME" >/dev/null 2>&1
}

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

# Idempotent: skip whichever of venv / dependencies / model is already ready.
prepare_langservice() {
  if langservice_ready; then
    log "language-service env ready: $LANG_PYTHON"
    return
  fi

  if ! command -v uv >/dev/null 2>&1; then
    local uv_hint
    case "$PLATFORM" in
      Darwin) uv_hint="brew install uv" ;;
      *)      uv_hint="curl -LsSf https://astral.sh/uv/install.sh | sh" ;;
    esac
    fail "language-service env is not ready and uv is not found. Install uv (${uv_hint}), or prepare ${LANG_PYTHON} manually (see internal/languageservice/MODEL.md)"
  fi
  command -v curl >/dev/null 2>&1 || fail "curl not found; cannot download the spaCy model"

  # Rebuild the venv wholesale when the interpreter is missing or "import spacy"
  # fails (broken venv, or one synced from another platform). If only the model is
  # missing, keep the venv and install on demand below.
  if [ ! -x "$LANG_PYTHON" ] || ! "$LANG_PYTHON" -c "import spacy" >/dev/null 2>&1; then
    if [ -d "$REPO_DIR/.venv" ]; then
      log "venv broken or not cross-platform reusable, rebuilding: $REPO_DIR/.venv"
      rm -rf "$REPO_DIR/.venv"
    fi
    log "creating venv (Python 3.11): $REPO_DIR/.venv"
    uv venv --python 3.11 "$REPO_DIR/.venv" \
      || fail "failed to create the venv; make sure Python 3.11 is available (macOS: brew install python@3.11; Linux: uv python install 3.11 or distro packages)"
  fi

  log "installing Python dependencies (requirements.lock)"
  uv pip install -r "$LS_DIR/requirements.lock" --python "$LANG_PYTHON" \
    || fail "failed to install Python dependencies (network access to PyPI required)"

  if ! "$LANG_PYTHON" -c "import $MODEL_NAME" >/dev/null 2>&1; then
    mkdir -p "$MODEL_CACHE_DIR"
    local wheel="$MODEL_CACHE_DIR/$MODEL_WHEEL"
    if [ ! -f "$wheel" ] || [ "$(sha256_file "$wheel")" != "$MODEL_SHA256" ]; then
      log "downloading model ${MODEL_WHEEL} (~12.3 MB, network required)"
      curl -fL --retry 3 --connect-timeout 15 -o "$wheel" "$MODEL_URL" \
        || fail "failed to download the model: $MODEL_URL"
    fi
    local actual
    actual="$(sha256_file "$wheel")"
    if [ "$actual" != "$MODEL_SHA256" ]; then
      rm -f "$wheel"
      fail "model wheel checksum mismatch (expected ${MODEL_SHA256}, got ${actual}); cached file removed, please retry"
    fi
    log "installing model $MODEL_NAME ${MODEL_VERSION} (sha256 verified)"
    uv pip install "$wheel" --python "$LANG_PYTHON" \
      || fail "failed to install the model wheel"
  fi

  langservice_ready \
    || fail "language-service env still unusable after preparation (import spacy / $MODEL_NAME failed). Diagnose with: $LANG_PYTHON -c 'import spacy, $MODEL_NAME'"
  log "language-service env prepared: $LANG_PYTHON"
}

# Precheck for the port-probing tool: lsof on macOS, fallback to ss when lsof is
# missing on Linux; every other platform is rejected explicitly.
require_port_tool() {
  case "$PLATFORM" in
    Darwin)
      command -v lsof >/dev/null 2>&1 || fail "lsof not found (bundled with macOS); cannot detect port usage"
      ;;
    Linux)
      command -v lsof >/dev/null 2>&1 && return 0
      command -v ss >/dev/null 2>&1 || fail "neither lsof nor ss found; cannot detect port ${PROD_PORT} usage (Linux: install lsof or iproute2)"
      ;;
    *)
      fail "unsupported platform: $PLATFORM (this script supports macOS and Linux; use WSL on Windows)"
      ;;
  esac
}

# Print the PID listening on the production port (empty if none), choosing the tool
# by availability rather than platform. Both tools only see listeners of the current
# user; foreign usage surfaces in start/stop as a "not managed by this script" error.
port_pid() {
  if command -v lsof >/dev/null 2>&1; then
    lsof -nP -iTCP:"$PROD_PORT" -sTCP:LISTEN -t 2>/dev/null | head -n 1 || true
  else
    # A ss -ltnpH LISTEN line ends like users:(("subrewind",pid=1234,fd=9)); extract the pid.
    ss -ltnpH "sport = :$PROD_PORT" 2>/dev/null \
      | sed -n 's/.*pid=\([0-9][0-9]*\).*/\1/p' | head -n 1 || true
  fi
}

# Print the server PID managed by this script if it is still alive (empty otherwise).
# The number in the PID file may have been reused by the OS, so verify it still
# listens on the production port before signaling an unrelated process.
managed_pid() {
  [ -f "$PID_FILE" ] || return 0
  local pid
  pid="$(cat "$PID_FILE" 2>/dev/null || true)"
  [ -n "$pid" ] || return 0
  if [ "$pid" = "$(port_pid)" ]; then
    printf '%s' "$pid"
  fi
}

# Wait for a process to exit; returns 1 on timeout.
wait_exit() {
  local pid="$1" deadline=$((SECONDS + STOP_TIMEOUT))
  while kill -0 "$pid" 2>/dev/null; do
    (( SECONDS < deadline )) || return 1
    sleep 0.2
  done
  return 0
}

stop_process() {
  local pid
  pid="$(managed_pid)"
  if [ -z "$pid" ]; then
    local other
    other="$(port_pid)"
    if [ -n "$other" ]; then
      fail "port $PROD_PORT is held by PID $other, but it is not a server instance managed by this script (PID file missing or mismatched); handle it manually"
    fi
    rm -f "$PID_FILE"
    log "production instance not running, nothing to stop"
    return 0
  fi
  log "stopping production instance (PID ${pid}, SIGTERM)"
  kill -TERM "$pid" 2>/dev/null || true
  if ! wait_exit "$pid"; then
    log "graceful stop timed out (${STOP_TIMEOUT}s), sending SIGKILL"
    kill -KILL "$pid" 2>/dev/null || true
    while kill -0 "$pid" 2>/dev/null; do sleep 0.1; done
  fi
  rm -f "$PID_FILE"
  log "stopped"
}

health_body() {
  curl -fsS --max-time 3 "$PROD_HEALTH_URL" 2>/dev/null || true
}

# Poll the health check until success or timeout; prints the response body to stdout
# and returns 0. Return 1 = timeout; return 2 = the process exited midway (typically
# a port bind failure or config error) instead of waiting out the whole timeout.
wait_healthy() {
  local pid="$1" deadline=$((SECONDS + HEALTH_TIMEOUT)) body
  while (( SECONDS < deadline )); do
    body="$(health_body)"
    if [ -n "$body" ]; then
      printf '%s\n' "$body"
      return 0
    fi
    if ! kill -0 "$pid" 2>/dev/null; then
      return 2
    fi
    sleep 0.5
  done
  return 1
}

# Print the tail of the server log and the nohup log. The server writes one file
# per day (subrewind-<YYYY-MM-DD>.log), so the newest of them is today's; the
# glob matches only the dated names, never subrewind.nohup.log.
print_log_tail() {
  local log
  log="$(ls -1t "$PROD_DATA_DIR"/logs/subrewind-*.log 2>/dev/null | head -n 1 || true)"
  if [ -n "$log" ] && [ -f "$log" ]; then
    printf -- '--- %s ---\n' "$log" >&2
    tail -n 20 "$log" >&2 || true
  fi
  if [ -s "$NOHUP_LOG" ]; then
    printf -- '--- %s ---\n' "$NOHUP_LOG" >&2
    tail -n 20 "$NOHUP_LOG" >&2 || true
  fi
}

start_process() {
  local pid
  pid="$(managed_pid)"
  if [ -n "$pid" ]; then
    log "production instance already running (PID ${pid}); not starting again. Use ./deploy.sh restart to reload"
    return 0
  fi
  pid="$(port_pid)"
  if [ -n "$pid" ]; then
    fail "port $PROD_PORT is already held by PID $pid, which is not a server instance managed by this script"
  fi

  prepare_langservice
  mkdir -p "$PROD_DATA_DIR/logs"
  # The nohup log receives whatever the server writes outside its logger — Go
  # panics with stack traces and file paths. It is created by the shell's umask
  # (0644 by default), so tighten it to match the server's own log files.
  : >>"$NOHUP_LOG"
  chmod 600 "$NOHUP_LOG"

  # COOKIE_SECURE keeps its default auto: production is plain HTTP, and setting it
  # to true would stop browsers from sending the Cookie back. Start with absolute
  # paths so nothing depends on the caller's current directory.
  SUBREWIND_ADDR="$PROD_ADDR" \
  SUBREWIND_DATA_DIR="$PROD_DATA_DIR" \
  SUBREWIND_LOG_FILE="$PROD_LOG_FILE" \
  SUBREWIND_LOG_LEVEL="info" \
  SUBREWIND_LANGUAGESERVICE_PYTHON="$LANG_PYTHON" \
    nohup "$BIN" serve >>"$NOHUP_LOG" 2>&1 &
  pid=$!
  # Remove the job from the job table: otherwise, when the script kills it after a
  # failed start, bash echoes a "Terminated ..." job notice (with the full command
  # line) to stderr. Process tracking relies on $! above, not the job table.
  disown "$pid" 2>/dev/null || true
  echo "$pid" > "$PID_FILE"

  local body
  body="$(wait_healthy "$pid")" || {
    local rc=$?
    if [ "$rc" -eq 2 ]; then
      log "server process exited before becoming ready (PID ${pid}). Log tail:"
    else
      log "health check timed out (${HEALTH_TIMEOUT}s), start failed. Log tail:"
    fi
    print_log_tail
    # The process may be stuck mid-startup without exiting on its own; don't leave
    # it behind. Kill the freshly forked pid directly instead of going through
    # stop_process: the latter confirms identity by "PID matches the port listener",
    # which a stuck-startup process fails precisely because it holds no port yet.
    kill -TERM "$pid" 2>/dev/null || true
    if ! wait_exit "$pid"; then
      kill -KILL "$pid" 2>/dev/null || true
      while kill -0 "$pid" 2>/dev/null; do sleep 0.1; done
    fi
    rm -f "$PID_FILE"
    fail "server failed to become ready; stopped"
  }
  log "production instance started (PID ${pid}): $PROD_ADDR"
  printf '%s\n' "$body"
}

# Exit code: running and healthy -> 0; otherwise -> 1 (easy to check from scripts).
cmd_status() {
  local pid ok=0
  pid="$(managed_pid)"
  if [ -n "$pid" ]; then
    log "status: running (PID ${pid})"
  else
    log "status: stopped"
    ok=1
  fi
  pid="$(port_pid)"
  if [ -n "$pid" ]; then
    log "listening: ${PROD_ADDR} (PID ${pid})"
  else
    log "listening: none ($PROD_ADDR not being listened on)"
  fi
  local body
  body="$(health_body)"
  if [ -n "$body" ]; then
    log "health check: OK  $PROD_HEALTH_URL"
    printf '  %s\n' "$body"
  else
    log "health check: failed ($PROD_HEALTH_URL not responding)"
    ok=1
  fi
  return "$ok"
}

cmd_restart() {
  stop_process
  cmd_build
  start_process
}

cmd_start() {
  cmd_build
  local pid
  pid="$(managed_pid)"
  if [ -n "$pid" ]; then
    log "production instance already running (PID ${pid}); not starting again. Use ./deploy.sh restart to load the new binary"
    # Don't swap the running process for the new binary; its health is the outcome
    # of this start.
    cmd_status || fail "the running instance failed the health check; use ./deploy.sh restart"
    return 0
  fi
  start_process
}

main() {
  local sub="${1:-restart}"
  [ $# -le 1 ] || { usage >&2; fail "accepts at most one subcommand"; }
  case "$sub" in
    build)        cmd_build ;;
    start)        require_port_tool; cmd_start ;;
    stop)         require_port_tool; stop_process ;;
    restart)      require_port_tool; cmd_restart ;;
    status)       require_port_tool; cmd_status ;;
    -h|--help|help) usage ;;
    *) usage >&2; fail "unknown subcommand: $sub" ;;
  esac
}

main "$@"
