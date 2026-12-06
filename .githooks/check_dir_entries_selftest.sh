#!/usr/bin/env bash
# check_dir_entries_selftest.sh: self-test for
# .githooks/check_dir_entries.sh (at most 10 source files AND at most 10
# child code directories per code directory, as a ratchet).
#
# Guard cases build throwaway git repos under the system temp directory
# and run the real guard inside them, asserting:
#   1. a clean code directory passes;
#   2. 10 files pass and 11 files fail with TOO MANY ENTRIES;
#   3. the two limits are independent (10 files + 10 child directories
#      pass; 11 child directories fail);
#   4. test files do not count by default, and do with
#      DIR_ENTRIES_COUNT_TESTS=1;
#   5. generated files are skipped;
#   6. testdata is invisible to the guard;
#   7. node_modules and dist are invisible to the guard;
#   8. an allowlisted directory that grows fails (the ratchet) and the
#      summary adds the recorded excess;
#   9. an allowlisted directory back within the limits fails with the
#      "remove it from" message (the list must shrink);
#  10. the repository root is excluded from the rule;
#  11. a malformed allowlist line fails closed;
#  12. the real repository passes with its seeded allowlist.
#
# mktemp -d is deliberately NOT used: this repository's Windows shells
# hand out a virtual /tmp path that child processes cannot resolve, so
# the temp root is built from the standard environment variables, and
# every path below is used in ways (shell redirects, git -C, awk file
# arguments) that survive Windows-style separators. No Windows path is
# ever passed through `awk -v`, whose values undergo backslash-escape
# processing.
set -uo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
guard="$script_dir/check_dir_entries.sh"
allowlist_file="$script_dir/dir_entries_allowlist.txt"

for required in "$guard" "$allowlist_file"; do
	if [ ! -f "$required" ]; then
		printf 'check_dir_entries_selftest.sh: cannot find %s\n' "$required" >&2
		exit 1
	fi
done

tmp_base="$(mktemp -d "${TMPDIR:-${TEMP:-${TMP:-/tmp}}}/check_dir_entries_selftest.XXXXXX")" || tmp_base=
if [ -z "$tmp_base" ]; then
	printf 'check_dir_entries_selftest.sh: cannot create a scratch directory\n' >&2
	exit 1
fi
cleanup() {
	rm -rf -- "$tmp_base" || :
}
trap cleanup EXIT

failures=0

expect_status() {
	desc="$1"
	want="$2"
	got="$3"
	if [ "$got" -eq "$want" ]; then
		printf 'PASS: %s (exit %s)\n' "$desc" "$got"
	else
		printf 'FAIL: %s -- expected exit %s, got %s\n' "$desc" "$want" "$got"
		failures=$((failures + 1))
	fi
}

expect_output_contains() {
	desc="$1"
	got="$2"
	want="$3"
	case "$got" in
	*"$want"*)
		printf 'PASS: %s\n' "$desc"
		;;
	*)
		printf 'FAIL: %s -- output does not contain [%s]\n' "$desc" "$want"
		failures=$((failures + 1))
		;;
	esac
}

expect_output_lacks() {
	desc="$1"
	got="$2"
	want="$3"
	case "$got" in
	*"$want"*)
		printf 'FAIL: %s -- output contains [%s]\n' "$desc" "$want"
		failures=$((failures + 1))
		;;
	*)
		printf 'PASS: %s\n' "$desc"
		;;
	esac
}

# new_repo <n>: fresh throwaway git repo with an empty allowlist; its
# path on stdout, or empty on failure.
new_repo() {
	repo="$tmp_base/repo$1"
	rm -rf -- "$repo" || return 1
	if ! mkdir -p "$repo/.githooks"; then
		return 1
	fi
	if ! : >"$repo/.githooks/dir_entries_allowlist.txt"; then
		return 1
	fi
	if ! git -C "$repo" init -q >/dev/null 2>&1; then
		return 1
	fi
	printf '%s' "$repo"
}

# write_filler_at <repo> <path> <lines> [first-line]: a file at a
# possibly nested path under <repo> with exactly <lines> lines,
# optionally starting with a marker line. The path is a shell redirect
# target only -- never an awk -v value (escape processing).
write_filler_at() {
	r_dir="$1"
	r_path="$r_dir/$2"
	mkdir -p -- "$(dirname "$r_path")" || return 1
	awk -v lines="$3" -v first="${4:-}" 'BEGIN {
		if (first != "") {
			print first
			lines--
		}
		for (i = 1; i <= lines; i++) {
			print "filler line " i
		}
	}' >"$r_path"
}

# write_filler_set <repo> <dir> <base> <ext> <count>: <count> filler
# files named <base><i><ext> under <repo>/<dir>, written by ONE awk
# process (a per-file spawn loop is minutes on Windows).
write_filler_set() {
	s_repo="$1"
	s_dir="$2"
	s_base="$3"
	s_ext="$4"
	s_count="$5"
	if ! mkdir -p -- "$s_repo/$s_dir"; then
		return 1
	fi
	(
		cd "$s_repo/$s_dir" || exit 1
		awk -v count="$s_count" -v base="$s_base" -v ext="$s_ext" 'BEGIN {
			for (i = 1; i <= count; i++) {
				print "filler line " i > (base i ext)
			}
		}'
	) || return 1
}

# run_guard <repo> [extra args...]: runs the guard inside <repo>;
# leaves combined output in $out and the exit status in $status.
run_guard() {
	repo="$1"
	shift
	out="$(cd "$repo" && bash "$guard" "$@" 2>&1)"
	status=$?
}

# Case 1: a clean code directory passes.
repo="$(new_repo 1)"
if [ -z "$repo" ]; then
	printf 'FAIL: case 1: could not create the throwaway repo\n'
	failures=$((failures + 1))
else
	write_filler_set "$repo" src f .go 3
	(cd "$repo" && git add -A >/dev/null 2>&1)
	run_guard "$repo"
	expect_status "case 1: a clean code directory passes" 0 "$status"
fi

# Case 2: 10 files pass, 11 files fail.
repo="$(new_repo 2)"
if [ -z "$repo" ]; then
	printf 'FAIL: case 2: could not create the throwaway repo\n'
	failures=$((failures + 1))
else
	write_filler_set "$repo" src f .go 10
	(cd "$repo" && git add -A >/dev/null 2>&1)
	run_guard "$repo"
	expect_status "case 2: 10 source files in one directory pass" 0 "$status"
	write_filler_at "$repo" "src/f11.go" 3
	(cd "$repo" && git add -A >/dev/null 2>&1)
	run_guard "$repo"
	expect_status "case 2: 11 source files in one directory fail" 1 "$status"
	expect_output_contains "case 2: names the directory, its files and the excess" "$out" "TOO MANY ENTRIES: src has 11 files (max 10) and 0 child directories (max 10), an excess of 1"
fi

# Case 3: the two limits are independent: 10 files + 10 child
# directories pass; 11 child directories fail.
repo="$(new_repo 3)"
if [ -z "$repo" ]; then
	printf 'FAIL: case 3: could not create the throwaway repo\n'
	failures=$((failures + 1))
else
	write_filler_set "$repo" parent f .go 10
	i=1
	while [ "$i" -le 10 ]; do
		write_filler_set "$repo" "parent/c$i" f .go 1
		i=$((i + 1))
	done
	(cd "$repo" && git add -A >/dev/null 2>&1)
	run_guard "$repo"
	expect_status "case 3: 10 files + 10 child directories (20 elements) pass" 0 "$status"
	write_filler_set "$repo" parent/c11 f .go 1
	(cd "$repo" && git add -A >/dev/null 2>&1)
	run_guard "$repo"
	expect_status "case 3: 11 child directories fail" 1 "$status"
	expect_output_contains "case 3: reports the child-directory count" "$out" "TOO MANY ENTRIES: parent has 10 files (max 10) and 11 child directories (max 10), an excess of 1"
fi

# Case 4: test files do not count by default; with the flag they do.
repo="$(new_repo 4)"
if [ -z "$repo" ]; then
	printf 'FAIL: case 4: could not create the throwaway repo\n'
	failures=$((failures + 1))
else
	write_filler_set "$repo" src f .go 10
	write_filler_set "$repo" src f _test.go 12
	(cd "$repo" && git add -A >/dev/null 2>&1)
	run_guard "$repo"
	expect_status "case 4: test files do not count by default" 0 "$status"
	out="$(cd "$repo" && DIR_ENTRIES_COUNT_TESTS=1 bash "$guard" 2>&1)"
	status=$?
	expect_status "case 4: test files count with DIR_ENTRIES_COUNT_TESTS=1" 1 "$status"
	expect_output_contains "case 4: reports the test-inclusive file count" "$out" "src has 22 files"
	expect_output_contains "case 4: marks the summary as test-counting" "$out" "(test files counted)"
	run_guard "$repo" --count-tests
	expect_status "case 4: --count-tests behaves like the env var" 1 "$status"
fi

# Case 5: generated files are not counted.
repo="$(new_repo 5)"
if [ -z "$repo" ]; then
	printf 'FAIL: case 5: could not create the throwaway repo\n'
	failures=$((failures + 1))
else
	write_filler_set "$repo" src f .go 10
	write_filler_at "$repo" "src/gen.go" 3 "// Code generated by tool. DO NOT EDIT."
	(cd "$repo" && git add -A >/dev/null 2>&1)
	run_guard "$repo"
	expect_status "case 5: a generated file is not counted" 0 "$status"
	expect_output_contains "case 5: reports the generated skip" "$out" "generated skipped"
fi

# Case 6: testdata is invisible -- its files are not files of the
# parent and the testdata directory itself is not a code directory.
repo="$(new_repo 6)"
if [ -z "$repo" ]; then
	printf 'FAIL: case 6: could not create the throwaway repo\n'
	failures=$((failures + 1))
else
	write_filler_set "$repo" src f .go 11
	write_filler_set "$repo" src/testdata t .go 9
	(cd "$repo" && git add -A >/dev/null 2>&1)
	run_guard "$repo"
	expect_status "case 6: testdata content is invisible" 1 "$status"
	expect_output_contains "case 6: parent counts only its own files, not testdata" "$out" "src has 11 files"
	expect_output_lacks "case 6: testdata is never reported" "$out" "TOO MANY ENTRIES: src/testdata"
fi

# Case 7: node_modules and dist are invisible.
repo="$(new_repo 7)"
if [ -z "$repo" ]; then
	printf 'FAIL: case 7: could not create the throwaway repo\n'
	failures=$((failures + 1))
else
	write_filler_set "$repo" src f .go 10
	write_filler_at "$repo" "src/dist/x.ts" 3
	write_filler_at "$repo" "src/node_modules/y.ts" 3
	(cd "$repo" && git add -A >/dev/null 2>&1)
	run_guard "$repo"
	expect_status "case 7: dist and node_modules are invisible" 0 "$status"
fi

# Case 8: the ratchet -- an allowlisted directory that grows fails; at
# its recorded excess it passes; the summary adds the recorded excess.
repo="$(new_repo 8)"
if [ -z "$repo" ]; then
	printf 'FAIL: case 8: could not create the throwaway repo\n'
	failures=$((failures + 1))
else
	write_filler_set "$repo" big f .go 13
	printf 'big 3\n' >"$repo/.githooks/dir_entries_allowlist.txt"
	(cd "$repo" && git add -A >/dev/null 2>&1)
	run_guard "$repo"
	expect_status "case 8: allowlisted directory at its recorded excess passes" 0 "$status"
	expect_output_contains "case 8: summary reports the total excess" "$out" "total excess 3"
	write_filler_at "$repo" "big/f14.go" 3
	(cd "$repo" && git add -A >/dev/null 2>&1)
	run_guard "$repo"
	expect_status "case 8: allowlisted directory grown by one file fails" 1 "$status"
	expect_output_contains "case 8: reports the growth against the recorded excess" "$out" "RATCHET VIOLATION: big grew to an excess of 4"
	expect_output_contains "case 8: names the recorded excess" "$out" "allowlist records 3"
fi

# Case 9: a directory back within both limits must be removed from the
# allowlist; keeping the line would silently turn the ratchet into an
# exemption list.
repo="$(new_repo 9)"
if [ -z "$repo" ]; then
	printf 'FAIL: case 9: could not create the throwaway repo\n'
	failures=$((failures + 1))
else
	write_filler_set "$repo" big f .go 10
	printf 'big 1\n' >"$repo/.githooks/dir_entries_allowlist.txt"
	(cd "$repo" && git add -A >/dev/null 2>&1)
	run_guard "$repo"
	expect_status "case 9: allowlisted directory now within the limits fails" 1 "$status"
	expect_output_contains "case 9: names the directory and its new counts" "$out" "RATCHET CLEANUP: big is now within the limits (10 files, 0 child directories"
	expect_output_contains "case 9: asks for the allowlist line to be removed" "$out" "remove it from"
fi

# Case 10: the repository root is excluded from the rule entirely.
repo="$(new_repo 10)"
if [ -z "$repo" ]; then
	printf 'FAIL: case 10: could not create the throwaway repo\n'
	failures=$((failures + 1))
else
	write_filler_set "$repo" . root .go 30
	(cd "$repo" && git add -A >/dev/null 2>&1)
	run_guard "$repo"
	expect_status "case 10: root-level files are exempt" 0 "$status"
fi

# Case 11: a malformed allowlist line is a broken guard input.
repo="$(new_repo 11)"
if [ -z "$repo" ]; then
	printf 'FAIL: case 11: could not create the throwaway repo\n'
	failures=$((failures + 1))
else
	write_filler_set "$repo" src f .go 3
	printf 'src notanumber\n' >"$repo/.githooks/dir_entries_allowlist.txt"
	(cd "$repo" && git add -A >/dev/null 2>&1)
	run_guard "$repo"
	expect_status "case 11: a malformed allowlist line fails closed" 1 "$status"
	expect_output_contains "case 11: names the expected format" "$out" "<directory> <excess>"
fi

# Case 12: the real repository passes with its seeded allowlist.
out="$(bash "$guard" 2>&1)"
status=$?
expect_status "case 12: unmocked guard run on the real repository exits 0" 0 "$status"
expect_output_contains "case 12: summary reports the seeded allowlist size" "$out" "2 allowlisted over the limits"

if [ "$failures" -gt 0 ]; then
	printf 'check_dir_entries_selftest: %d failure(s)\n' "$failures"
	exit 1
fi
printf 'check_dir_entries_selftest: all cases passed\n'
exit 0
