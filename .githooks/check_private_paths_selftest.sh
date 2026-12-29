#!/usr/bin/env bash
# check_private_paths_selftest.sh: runs check_private_paths.sh in throwaway
# repositories. Paths are put together from parts: this file is checked too.
set -uo pipefail

guard="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check_private_paths.sh"
tmp="$(mktemp -d "${TMPDIR:-${TEMP:-${TMP:-/tmp}}}/check_private_paths_selftest.XXXXXX")" || exit 1
trap 'rm -rf -- "$tmp"' EXIT
git -C "$tmp" init -q || exit 1

failures=0
# expect <exit status> <description> <line of text>
expect() {
	printf 'before\n%s\nafter\n' "$3" >"$tmp/file.md"
	git -C "$tmp" add file.md
	(cd "$tmp" && bash "$guard" >/dev/null 2>&1)
	got=$?
	if [ "$got" -eq "$1" ]; then
		printf 'PASS: %s\n' "$2"
	else
		printf 'FAIL: %s: expected exit %s, got %s\n' "$2" "$1" "$got"
		failures=$((failures + 1))
	fi
}

u=Users h=home d=dev p=Mallory
expect 1 'a Windows home folder' "see C:\\$u\\$p\\AppData"
expect 1 'an escaped Windows home folder' "\"C:\\\\$u\\\\$p\\\\x\""
expect 1 'a home folder with slashes' "C:/$u/$p/x"
expect 1 'a Git Bash home folder' "cd /c/$u/$p/x"
expect 1 'a macOS home folder' "(/$u/$p/x)"
expect 1 'a Linux home folder' "/$h/$p/x"
expect 1 'a development folder in a drive root' "D:\\$d\\thing"
expect 1 'the same in Git Bash' "cd /d/$d/thing"
expect 1 'a real name beside an invented one' "/$h/user/x and /$h/$p/x"
expect 1 'a name that starts like an invented one' "/$h/test$p/x"
expect 0 'invented names' "/$h/user/x C:\\$u\\me\\x /$u/alice/x"
expect 0 'placeholders' "<repo>/x <home>/y /$h/<name>/z C:\\$u\\%USERNAME%"
expect 0 'a longer path or a URL' "internal/$h/$p.go https://example.com/$u/$p /$d/null"

(cd "$(dirname "$guard")/.." && bash "$guard") || failures=$((failures + 1))
[ "$failures" -eq 0 ] || { printf '%s case(s) failed\n' "$failures"; exit 1; }
