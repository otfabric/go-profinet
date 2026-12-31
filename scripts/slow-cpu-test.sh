#!/bin/sh
# Runs the tests on a fraction of a processor (SLOW_CPUS, default 0.25):
# a timeout or an order of events that only a fast machine gives fails
# here. The test binaries are built on the host at full speed and each runs
# in a container of its own with that processor quota, SLOW_JOBS at a time
# (default 4), without network or privileges.
# Usage: scripts/slow-cpu-test.sh [package patterns] (default: every
# package but the examples and tools). SLOW_FLAGS adds test flags, for
# example -test.run=TestName. Needs Docker.
set -eu
cd "$(dirname "$0")/.."
SLOW_CPUS=${SLOW_CPUS:-0.25}
SLOW_JOBS=${SLOW_JOBS:-4}
SLOW_TIMEOUT=${SLOW_TIMEOUT:-20m}
SLOW_IMAGE=${SLOW_IMAGE:-golang:1.26-bookworm}
export GOWORK=off CGO_ENABLED=0 GOOS=linux
module=$(go list -m)
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT INT TERM
if [ $# -eq 0 ]; then
	# On its own line: a go list that fails ends the script.
	all=$(go list ./...)
	# shellcheck disable=SC2046
	set -- $(echo "$all" | grep -Ev '/(examples?|cmd|interop|versions)(/|$)')
	[ $# -gt 0 ] || { echo "no packages to test" >&2; exit 1; }
fi
# Built together: the packages share most of their dependencies.
mkdir "$out/bin" "$out/log"
pkgs=$(go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' "$@")
for p in $pkgs; do
	go test -c -o "$out/bin/$(echo "${p#"$module"}" | sed 's|^/||; s|/|__|g; s|^$|root|')" "$p"
done
# The source is mounted at its own path: tests find fixtures by the path
# they were compiled from.
run() {
	n=$1
	dir=$(echo "$n" | sed 's|__|/|g')
	[ "$n" = root ] && dir=.
	start=$(date +%s)
	# shellcheck disable=SC2086
	if docker run --rm --network none --cpus "$SLOW_CPUS" --tmpfs /tmp \
		-v "$PWD":"$PWD":ro -v "$out/bin":/tests:ro -w "$PWD/$dir" "$SLOW_IMAGE" \
		"/tests/$n" -test.timeout="$SLOW_TIMEOUT" ${SLOW_FLAGS:-} >"$out/log/$n" 2>&1; then
		echo "ok    $dir ($(($(date +%s) - start)) s on $SLOW_CPUS CPU)"
	else
		echo "FAIL  $dir ($(($(date +%s) - start)) s on $SLOW_CPUS CPU)"
		tail -n 60 "$out/log/$n" | sed 's/^/      /'
		: >"$out/failed"
	fi
}
[ -n "$pkgs" ] || { echo "no tests in $*" >&2; exit 1; }
echo "$(echo "$pkgs" | wc -l | tr -d ' ') packages with tests"
i=0
for f in "$out"/bin/*; do
	run "$(basename "$f")" &
	i=$((i + 1))
	if [ $((i % SLOW_JOBS)) -eq 0 ]; then wait; fi
done
wait
[ ! -e "$out/failed" ]
