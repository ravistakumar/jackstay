#!/bin/sh
# End-to-end check of the documented CLI flows, with a freshly built
# jackstay, a throwaway repository and a temporary JACKSTAY_HOME. CI runs it
# on Linux and macOS (`make e2e`). The kill -9 flow is the crash demo
# (`make demo`); this script covers everything a user does around it:
#
#   1. the README quick start: a gate, diff, approve, verify
#   2. an on_fail loop, a reject that loops back, then an approve
#   3. a failing stage: status, show with stderr, retry --stage
#   4. cancel, and the gate it supersedes
#   5. refusals and their exit codes
#   6. reading with the daemon stopped, naming a run by its branch
#
# It exits non-zero at the first check that fails and prints why.
set -eu

fail() { echo "e2e: FAIL: $*" >&2; exit 1; }
step() { printf '\n== %s ==\n' "$*"; }

root=$(cd "$(dirname "$0")/.." && pwd -P)
tmp=$(mktemp -d)
tmp=$(cd "$tmp" && pwd -P) # jackstay refuses paths through a symbolic link (macOS /var)
export JACKSTAY_HOME="$tmp/home"
cleanup() {
	"$tmp/bin/jackstay" down >/dev/null 2>&1 || true
	rm -rf "$tmp"
}
trap cleanup EXIT INT TERM

step "build"
(cd "$root" && go build -o "$tmp/bin/jackstay" ./cmd/jackstay)
PATH="$tmp/bin:$PATH"
export PATH
jackstay version

repo="$tmp/repo"
mkdir -p "$repo/.jackstay"
cd "$repo"
git init -q -b main
git config user.name "E2E"
git config user.email "e2e@example.com"
printf '#!/bin/sh\necho "hello, ${1:-world}"\n' >greet.sh
git add greet.sh
git commit -q -m "greet"

# field <json> <key>: the first string or bool value of key in the JSON.
field() {
	printf '%s\n' "$1" | sed -n "s/^ *\"$2\": \"\{0,1\}\([^\",]*\)\"\{0,1\},\{0,1\}\$/\1/p" | head -n 1
}

# wait_for <run> <status|blocked>: wait until the run has that status, or
# for "blocked", waits for a person.
wait_for() {
	i=0
	while [ $i -lt 300 ]; do
		j=$(jackstay status --json "$1")
		if [ "$2" = blocked ]; then
			[ "$(field "$j" blocked)" = true ] && return 0
		else
			[ "$(field "$j" status)" = "$2" ] && return 0
		fi
		case "$(field "$j" status)" in
		completed | cancelled | failed)
			[ "$2" = blocked ] && { jackstay status "$1"; fail "run $1 ended while waiting for $2"; }
			;;
		esac
		i=$((i + 1))
		sleep 0.1
	done
	jackstay status "$1"
	fail "run $1 did not reach $2 in 30s"
}

# start <workflow file> <intent>: start a detached run, print its ID.
start() {
	jackstay run --detach --workflow "$1" "$2" | awk 'NR == 1 { print $1 }'
}

# expect_exit <code> <command…>: run the command, check its exit code.
expect_exit() {
	want=$1
	shift
	set +e
	"$@" >"$tmp/out" 2>&1
	got=$?
	set -e
	cat "$tmp/out"
	[ "$got" = "$want" ] || fail "'$*' exited $got, want $want"
}

step "1. quick start: gate, diff, approve, verify"
cat >"$tmp/quick.json" <<'EOF'
{"version": 1, "stages": [
  {"id": "change", "type": "command", "run": ["sed -i.bak 's/world}\"/world}!\"/' greet.sh", "rm greet.sh.bak"]},
  {"id": "test",   "type": "command", "run": ["sh greet.sh | grep -q '!'"], "timeout": "1m"},
  {"id": "review", "type": "gate",    "show": ["diff", "test"]},
  {"id": "ship",   "type": "command", "run": ["git log --oneline -1"], "idempotent": false}
]}
EOF
r1=$(start "$tmp/quick.json" "Make greet excited")
[ -n "$r1" ] || fail "run printed no ID"
wait_for "$r1" blocked
jackstay gates | grep -q "review.1  $r1" || fail "gates does not list review.1"
jackstay diff "$r1" review.1 | grep -q '^+echo "hello, ${1:-world}!"' || fail "the gate's diff is not the change"
jackstay approve review.1 --run "$r1" --comment "looks good"
wait_for "$r1" completed
jackstay status "$r1"
jackstay verify "$r1" | grep -q "$r1 ok" || fail "verify did not pass"
branch=$(git for-each-ref --format='%(refname:short)' 'refs/heads/jackstay/make-greet-excited-*')
[ -n "$branch" ] || fail "no branch for the run"
git log -1 --format='%(trailers:key=Jackstay-Run,valueonly)' "$branch" | grep -q "$r1" || fail "the commit has no Jackstay-Run trailer"
[ "$(git rev-parse --abbrev-ref HEAD)" = main ] || fail "the checkout's branch changed"
git diff --quiet || fail "the checkout changed"

step "2. a loop, a reject, an approve"
cat >"$tmp/loop.json" <<'EOF'
{"version": 1, "stages": [
  {"id": "change", "type": "command", "run": ["echo tried >> attempts.txt"]},
  {"id": "test",   "type": "command", "run": ["n=$(wc -l < attempts.txt); [ $n -ge 2 ] || { echo \"only $n\"; exit 1; }"], "on_fail": "change", "max_loops": 3},
  {"id": "review", "type": "gate",    "show": ["diff"], "on_reject": "change"}
]}
EOF
r2=$(start "$tmp/loop.json" "Loop until it passes")
wait_for "$r2" blocked
jackstay status "$r2" | grep -q "test.2 .*succeeded" || fail "the test did not loop back and pass"
jackstay reject review.1 --run "$r2" --comment "one more try"
wait_for "$r2" blocked
jackstay status "$r2" | grep -q "review.2 .*open" || fail "the reject did not loop back to a new gate"
jackstay approve review.2 --run "$r2"
wait_for "$r2" completed

step "3. a failing stage: status, show, retry"
marker="$tmp/ready"
cat >"$tmp/flaky.json" <<EOF
{"version": 1, "stages": [
  {"id": "check", "type": "command", "run": ["echo checking", "test -e '$marker' || { echo 'not ready yet' >&2; exit 1; }"]}
]}
EOF
r3=$(start "$tmp/flaky.json" "Fail then retry")
wait_for "$r3" failed
jackstay status "$r3" | grep -q "reason check.1 failed (exit)" || fail "status does not give the reason"
jackstay show "$r3" | grep -q '^  ! not ready yet$' || fail "show does not print the stderr"
touch "$marker"
jackstay retry "$r3" --stage check
wait_for "$r3" completed
expect_exit 3 jackstay retry "$r3"

step "4. cancel"
cat >"$tmp/slow.json" <<'EOF'
{"version": 1, "stages": [
  {"id": "soak",   "type": "command", "run": ["sleep 60"]},
  {"id": "review", "type": "gate"}
]}
EOF
r4=$(start "$tmp/slow.json" "Long soak")
i=0
until jackstay status "$r4" | grep -q "▶ soak.1"; do
	i=$((i + 1))
	[ $i -lt 300 ] || fail "soak.1 never started"
	sleep 0.1
done
jackstay cancel "$r4" --reason "not today"
wait_for "$r4" cancelled
jackstay status "$r4" | grep -q "■ soak.1" || fail "the cancelled stage is not marked"

step "5. refusals and exit codes"
r5=$(start "$tmp/loop.json" "Refusals")
wait_for "$r5" blocked
expect_exit 3 env JACKSTAY_AGENT=1 jackstay approve review.1 --run "$r5"
expect_exit 2 jackstay decide review.1 rerun --run "$r5"
expect_exit 2 jackstay approve
jackstay approve review.1 --run "$r5"
wait_for "$r5" completed
expect_exit 1 jackstay approve review.1 --run "$r5"
expect_exit 1 jackstay status run_nosuchrun

step "6. reading without a daemon; naming a run by its branch"
jackstay down
jackstay status >/dev/null
jackstay gates
jackstay show "$r3" >/dev/null
branch3=$(git for-each-ref --format='%(refname:short)' 'refs/heads/jackstay/fail-then-retry-*')
jackstay status "$branch3" | grep -q "^run $r3\$" || fail "naming a run by its branch did not work"
jackstay verify | tee "$tmp/verify"
grep -q FAIL "$tmp/verify" && fail "verify found a problem"
[ "$(grep -c ' ok ' "$tmp/verify")" -ge 6 ] || fail "verify checked fewer runs than expected"

printf '\ne2e: all checks passed\n'
