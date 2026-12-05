#!/bin/sh
# The crash demo: kill -9 the jackstay daemon while a step runs, and watch
# the step finish, the run resume, and `jackstay verify` catch a flipped byte.
#
# Everything happens in a new temporary directory: the jackstay binary, the
# data dir (JACKSTAY_HOME) and a throwaway git repository. ~/.jackstay and
# your own repositories are never touched. The directory is removed on exit.
#
# Needs: go, git 2.40 or later, and a POSIX sh. Run it from anywhere:
#
#	sh examples/crash-demo/run.sh

set -eu

here=$(cd "$(dirname "$0")" && pwd -P)
root=$(cd "$here/../.." && pwd -P)

if [ -n "${JACKSTAY_AGENT:-}" ]; then
	echo "JACKSTAY_AGENT is set: this shell runs inside a jackstay attempt, where" >&2
	echo "jackstay refuses gate decisions. Run the demo from your own shell." >&2
	exit 1
fi

# pwd -P: jackstay refuses worktree paths with symbolic links in them, and
# macOS's $TMPDIR is under /var, a link to /private/var.
work=$(mktemp -d "${TMPDIR:-/tmp}/jackstay-crash-demo.XXXXXX")
work=$(cd "$work" && pwd -P)
js="$work/bin/jackstay"
JACKSTAY_HOME="$work/home"
export JACKSTAY_HOME
repo="$work/repo"
shim_pid=

# stop_steps stops what `jackstay down` leaves running: the shims (from
# started.json) and their steps' process groups (from child.json) of every
# attempt that has no exit.json yet. Without it, an abort while build runs
# would leave the shim and its `sleep 5` behind, the shim trying to restart
# a daemon from a binary that is about to be removed. An attempt with an
# exit.json is over (the shim writes it last), so its pids are left alone:
# they may belong to someone else by now.
stop_steps() {
	pids=
	groups=
	for d in "$JACKSTAY_HOME"/runs/*/attempts/*; do
		[ -d "$d" ] && [ ! -e "$d/exit.json" ] || continue
		if [ -f "$d/started.json" ]; then
			p=$(sed -n 's/.*"shim_pid":\([0-9][0-9]*\).*/\1/p' "$d/started.json")
			[ -n "$p" ] && pids="$pids $p"
		fi
		if [ -f "$d/child.json" ]; then
			p=$(sed -n 's/.*"pgid":\([0-9][0-9]*\).*/\1/p' "$d/child.json")
			[ -n "$p" ] && groups="$groups $p"
		fi
	done
	for p in $groups; do
		kill -TERM -- "-$p" 2>/dev/null || true
	done
	for p in $pids; do
		kill -TERM "$p" 2>/dev/null || true
	done
	# Give them up to 3 seconds to go.
	tries=15
	while [ "$tries" -gt 0 ]; do
		alive=
		for p in $pids; do
			kill -0 "$p" 2>/dev/null && alive=1
		done
		for p in $groups; do
			kill -0 -- "-$p" 2>/dev/null && alive=1
		done
		[ -n "$alive" ] || return 0
		tries=$((tries - 1))
		sleep 0.2
	done
}

cleanup() {
	status=$?
	trap - EXIT INT TERM
	if [ -x "$js" ] && [ -d "$JACKSTAY_HOME" ]; then
		"$js" down >/dev/null 2>&1 || true
	fi
	# After an abort a step may still be running.
	if [ -d "$JACKSTAY_HOME" ]; then
		stop_steps || true
	fi
	# Blobs and sealed journals are read-only; make them removable.
	chmod -R u+w "$work" 2>/dev/null || true
	rm -rf "$work"
	exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

step() {
	echo
	echo "== $* =="
}

die() {
	echo "crash-demo: $*" >&2
	exit 1
}

# wait_for <seconds> <description> <command...>: run the command every
# 200ms until it succeeds, or fail after the given number of seconds.
wait_for() {
	secs=$1
	what=$2
	shift 2
	tries=$((secs * 5))
	while ! "$@" >/dev/null 2>&1; do
		tries=$((tries - 1))
		[ "$tries" -gt 0 ] || die "timed out after ${secs}s waiting for $what"
		sleep 0.2
	done
}

# git without the user's hooks or signing, for setting up the repository.
g() {
	git -C "$repo" -c core.hooksPath=/dev/null -c commit.gpgsign=false "$@"
}

step "build jackstay"
(cd "$root" && go build -o "$js" ./cmd/jackstay)
echo "built $js"
git --version

step "make a throwaway repository with a workflow"
mkdir -p "$repo/.jackstay"
git init -q "$repo"
g symbolic-ref HEAD refs/heads/main
g config user.name "Crash Demo"
g config user.email "crash-demo@example.invalid"
echo "crash demo" >"$repo/README.md"
cat >"$repo/.jackstay/workflow.json" <<'EOF'
{"version": 1, "stages": [
  {"id": "build", "type": "command", "run": ["sleep 5; echo built >> build.txt"], "timeout": "10m"},
  {"id": "approve", "type": "gate", "show": ["diff", "build"]},
  {"id": "ship", "type": "command", "run": ["echo shipped >> ship.txt"], "timeout": "10m"}
]}
EOF
g add -A
g commit -q -m "initial"
echo "repo $repo"
cat "$repo/.jackstay/workflow.json"

step "start a run"
cd "$repo"
out=$("$js" run --detach "crash demo")
echo "$out"
run=$(echo "$out" | awk 'NR == 1 { print $1 }')
case $run in
run_*) ;;
*) die "jackstay run printed no run ID" ;;
esac
runs="$JACKSTAY_HOME/runs/$run"

step "wait until build is running"
# The shim claims the attempt (started.json), then the daemon journals
# attempt.started. Wait for both, so the kill lands while the step runs.
started() {
	"$js" log "$run" | grep -q ' attempt\.started build\.1\.a1 '
}
wait_for 60 "the build step to start" started
started_json=$(cat "$runs"/attempts/build.1.*/started.json)
shim_pid=$(echo "$started_json" | sed -n 's/.*"shim_pid":\([0-9][0-9]*\).*/\1/p')
[ -n "$shim_pid" ] || die "no shim_pid in started.json"
"$js" status "$run"

step "kill -9 the daemon"
daemon_pid=$(sed -n 's/.*"pid":\([0-9][0-9]*\).*/\1/p' "$JACKSTAY_HOME/daemon.lock")
[ -n "$daemon_pid" ] || die "no pid in daemon.lock"
kill -9 "$daemon_pid"
daemon_gone() { ! kill -0 "$daemon_pid" 2>/dev/null; }
wait_for 10 "daemon $daemon_pid to die" daemon_gone
echo "killed daemon $daemon_pid"

step "the step keeps running without a daemon"
if kill -0 "$shim_pid" 2>/dev/null; then
	echo "shim $shim_pid is alive: build is still running"
else
	die "shim $shim_pid is gone; the step should have outlived the daemon"
fi
# status reads the journals directly; it needs no daemon.
"$js" status "$run"

step "restart the daemon"
# A shim that sees the daemon gone may already have started a new one, in
# which case this says "already running".
"$js" up

step "wait for the gate"
gate_line() { "$js" gates "$run" | grep -q .; }
wait_for 60 "the approve gate to open" gate_line
gates=$("$js" gates "$run")
echo "$gates"
gate=$(echo "$gates" | awk 'NR == 1 { print $1 }')
digest=$(echo "$gates" | awk 'NR == 1 { print $4 }')
echo "gate $gate shows subject digest $digest; approve echoes it as seen"

step "approve"
"$js" approve "$gate" --run "$run"

step "wait for the run to complete"
completed() { "$js" status "$run" | grep -qx 'status completed'; }
wait_for 60 "the run to complete" completed
"$js" status "$run"

step "build ran exactly once"
wt="$JACKSTAY_HOME/worktrees/$run"
lines=$(wc -l <"$wt/build.txt" | tr -d ' ')
echo "build.txt:"
sed 's/^/  /' "$wt/build.txt"
echo "build.txt has $lines line(s)"
[ "$lines" -eq 1 ] || die "build.txt has $lines lines, want 1"
echo "the run branch, with jackstay's trailers on the harness commits:"
git -C "$repo" log --format='  %h %s%n%(trailers:only,unfold)' "main..$(git -C "$wt" rev-parse --abbrev-ref HEAD)" | sed '/^$/d; s/^Jackstay/    Jackstay/'

step "what the run's journal says about the crash"
# One build attempt: started under the first daemon, exited under the
# second. run.recovered is the run's first record in the new daemon epoch.
"$js" log "$run" | grep -E ' (attempt\.|run\.recovered|gate\.decided|run\.completed)' | cut -c1-110

step "verify the run"
"$js" verify "$run"

step "flip one byte inside record 3 of events.log"
log="$runs/events.log"
chmod u+w "$log" # sealed journals are read-only
# Record 3 starts after the first two lines. 70 bytes into it is inside the
# JSON (the 64-hex hash and a space come first), never the line feed.
off=$(($(head -n 2 "$log" | wc -c) + 70))
old=$(dd if="$log" bs=1 skip="$off" count=1 2>/dev/null)
new=x
[ "$old" = x ] && new=y
printf %s "$new" | dd of="$log" bs=1 seek="$off" count=1 conv=notrunc 2>/dev/null
echo "byte $off: '$old' -> '$new'"

step "verify again: it must fail and name the record"
set +e
vout=$("$js" verify "$run" 2>&1)
vcode=$?
set -e
echo "$vout"
echo "exit status $vcode"
[ "$vcode" -ne 0 ] || die "verify exited 0 after the journal was changed"
echo "$vout" | grep -q 'record seq 3 is bad' || die "verify did not name seq 3"

step "done"
echo "the daemon was killed mid-step, the step ran once, and the change to the journal was caught"
