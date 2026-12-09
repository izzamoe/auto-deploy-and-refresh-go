#!/usr/bin/env bash
# T112 (NFR-014, research R-C3, data-model §4): the real v1.18.0 binary must start on a database
# that the current (003) binary has migrated, must refuse a scoped token (401, fail-closed) and
# must still accept a legacy token (200).
#
#   bash scripts/downgrade-check.sh            # exit 0 = the downgrade behaves as designed
#
# Read-only on the repository: v1.18.0 is exported with `git archive` into a temporary directory
# (no branch, tag or worktree is created). Everything runs on 127.0.0.1 with a random port, a
# temporary database and a temporary APP_ENV_DIR; no secret value is printed. The tag can be
# overridden for a fork (OLD_REF=<tag>), the default is v1.18.0. The release-provider build that
# live databases already run (migration v2, PR #4) is checked with OLD_REF=35bdbf6: the merged
# binary migrates to v5 (003 phases 1-3 are v3, v4, v5) and that build must still start on it.
set -euo pipefail

OLD_REF="${OLD_REF:-v1.18.0}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WORK="$(mktemp -d)"
SERVER_PID=""

stop_server() {
	if [ -n "$SERVER_PID" ] && kill -0 "$SERVER_PID" 2>/dev/null; then
		kill "$SERVER_PID" 2>/dev/null || true
		wait "$SERVER_PID" 2>/dev/null || true
	fi
	SERVER_PID=""
}
cleanup() {
	stop_server
	rm -rf "$WORK"
}
trap cleanup EXIT

fail() {
	echo "downgrade-check: FAIL: $*" >&2
	for f in "$WORK"/new.log "$WORK"/old.log; do
		[ -f "$f" ] && { echo "--- tail of $f" >&2; tail -n 15 "$f" >&2; }
	done
	exit 1
}

for tool in git go curl jq tar; do
	command -v "$tool" >/dev/null || fail "$tool is required"
done

free_port() {
	# Bind port 0 on loopback, read the port back, release it.
	python3 -I -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1]);s.close()'
}

# --- 1. build the old binary (from git, read-only) and the new binary (this tree) -------------
mkdir "$WORK/old-src" "$WORK/bin"
git -C "$ROOT" rev-parse --verify --quiet "$OLD_REF^{commit}" >/dev/null || fail "$OLD_REF is not a known ref"
git -C "$ROOT" archive "$OLD_REF" | tar -x -C "$WORK/old-src"
echo "building $OLD_REF ..."
(cd "$WORK/old-src" && go build -o "$WORK/bin/auto-deploy-old" ./cmd/server) || fail "cannot build $OLD_REF"
echo "building the current tree ..."
(cd "$ROOT" && go build -o "$WORK/bin/auto-deploy-new" ./cmd/server) || fail "cannot build the current tree"

DB="$WORK/data/deploy-queue.db"
mkdir "$WORK/data" "$WORK/env"

# The same variables for both binaries: the database and the session key are shared on purpose.
start_server() { # start_server <binary> <log> <port>
	local bin="$1" log="$2" port="$3"
	env -i PATH="$PATH" HOME="$WORK" \
		LISTEN_ADDR="127.0.0.1:$port" DEPLOY_QUEUE_DB_PATH="$DB" COOKIE_SECURE=false \
		APP_ENV_DIR="$WORK/env" WEBHOOK_SECRET=downgrade-check-bootstrap \
		DEPLOY_BINARY_PATH="$WORK/bootstrap-binary" DEPLOY_SERVICE_NAME=downgrade-check.service \
		GITHUB_REPO=example/downgrade ARTIFACT_NAME=downgrade-artifact \
		"$bin" >"$log" 2>&1 &
	SERVER_PID=$!
	local i
	for i in $(seq 1 120); do
		kill -0 "$SERVER_PID" 2>/dev/null || fail "$(basename "$bin") exited during start"
		if [ "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$port/admin/api/v1/session" || true)" = "401" ]; then
			return 0
		fi
		sleep 0.25
	done
	fail "$(basename "$bin") did not become ready"
}

# Browser-like headers: a mutation without them is refused with 403 csrf_rejected.
H=(-H "X-Admin-Request: true" -H "Sec-Fetch-Site: same-origin" -H "Content-Type: application/json")

# --- 2. the new binary migrates the database and creates one scoped and one legacy token -------
PORT="$(free_port)"
start_server "$WORK/bin/auto-deploy-new" "$WORK/new.log" "$PORT"
BASE="http://127.0.0.1:$PORT"
INITIAL="$(tr -d '\n' <"$WORK/data/initial-admin-password")"
NEWPASS="downgrade-check-$(date +%s)"
JAR="$WORK/jar"

code=$(curl -s -o /dev/null -w '%{http_code}' -c "$JAR" "${H[@]}" -H "Origin: $BASE" \
	-d "$(jq -n --arg p "$INITIAL" '{username:"admin",password:$p}')" "$BASE/admin/api/v1/session")
[ "$code" = 200 ] || fail "login on the new binary: HTTP $code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR" -c "$JAR" "${H[@]}" -H "Origin: $BASE" \
	-d "$(jq -n --arg c "$INITIAL" --arg n "$NEWPASS" '{currentPassword:$c,newPassword:$n}')" "$BASE/admin/api/v1/account/password")
[ "$code" = 200 ] || fail "password change on the new binary: HTTP $code"

SCOPED="$(curl -s -b "$JAR" "${H[@]}" -H "Origin: $BASE" \
	-d '{"name":"downgrade-scoped","scopes":["apps:read"],"appIds":["*"]}' "$BASE/admin/api/v1/tokens" | jq -r '.token // empty')"
LEGACY="$(curl -s -b "$JAR" "${H[@]}" -H "Origin: $BASE" \
	-d '{"name":"downgrade-legacy"}' "$BASE/admin/api/v1/tokens" | jq -r '.token // empty')"
[ -n "$SCOPED" ] || fail "the new binary did not create a scoped token"
[ -n "$LEGACY" ] || fail "the new binary did not create a legacy token (LEGACY_TOKEN_CREATE default?)"

# Control: on the NEW binary both tokens work, so a later 401 can only be the downgrade.
status() { curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $2" "$1/admin/api/v1/apps"; }
[ "$(status "$BASE" "$SCOPED")" = 200 ] || fail "control: the scoped token is not accepted by the new binary"
[ "$(status "$BASE" "$LEGACY")" = 200 ] || fail "control: the legacy token is not accepted by the new binary"
echo "new binary: scoped 200, legacy 200 (control)"
stop_server

# The database must really be at the 003 schema (not a v1.18.0 one) before the old binary opens it.
if command -v sqlite3 >/dev/null; then
	sqlite3 "$DB" "SELECT 'schema_migrations', MAX(version) FROM schema_migrations;" || true
fi

# --- 3. the old binary on the same database ----------------------------------------------------
PORT="$(free_port)"
start_server "$WORK/bin/auto-deploy-old" "$WORK/old.log" "$PORT"
BASE="http://127.0.0.1:$PORT"
got_scoped="$(status "$BASE" "$SCOPED")"
got_legacy="$(status "$BASE" "$LEGACY")"
echo "$OLD_REF binary: scoped $got_scoped, legacy $got_legacy"
[ "$got_scoped" = 401 ] || fail "scoped token on $OLD_REF: HTTP $got_scoped, want 401 (fail-closed)"
[ "$got_legacy" = 200 ] || fail "legacy token on $OLD_REF: HTTP $got_legacy, want 200"
stop_server

echo "downgrade-check: OK ($OLD_REF starts on a 003-migrated database; scoped 401, legacy 200)"
