#!/usr/bin/env bash
# check_private_paths.sh: no tracked text file may name a folder of somebody's
# own machine. The repository is public, and 96 commits once had to be rewritten
# to remove such paths (2026-12-28); most came in with checkpoints and plans.
#
# Refused: a home folder of a person who is not one of the invented names below,
# and a development folder in the root of a drive. Write paths relative to the
# repository, or with a placeholder such as <repo> or <home>.
set -uo pipefail

cd "$(git rev-parse --show-toplevel)" || exit 1

# Names examples and tests use. Do not add a real one.
invented='user|users|me|you|x|y|test|tester|alice|bob|runner|fixture|rush|name|username'
# One made-up path of an old review.
example='c:[\\/]+dev[\\/]+crush\.exe'

# A path starts at the line start or after a character no longer path would have.
start='(^|[^A-Za-z0-9_./$}-])'
drive='([a-z]:[\\/]+|/[a-z]/|/mnt/[a-z]/)'
home="$start($drive|/)users[\\\\/]+[A-Za-z0-9_][A-Za-z0-9_.-]*|$start/home/[A-Za-z0-9_][A-Za-z0-9_.-]*"
dev="$start$drive(ai_)?dev[\\\\/]+[A-Za-z0-9_.-]+"

found="$(git grep -nIoiE -e "$home" -e "$dev" -- .)"
status=$?
# 1 is "no match"; anything above is a failure of the search itself.
if [ "$status" -gt 1 ]; then
	printf 'check_private_paths.sh: git grep failed (exit %s); refusing to report a false pass\n' "$status" >&2
	exit 1
fi
bad="$(printf '%s\n' "$found" | grep -viE "(users[\\\\/]+|/home/)($invented)\$|$example\$" | grep -v '^$')"
if [ -n "$bad" ]; then
	printf '%s\n' "$bad"
	printf '\033[31mprivate-paths guard: the paths above name a folder of a real machine; use a path relative to the repository or a placeholder\033[0m\n'
	exit 1
fi
printf '\033[32mprivate-paths guard: no machine paths in tracked files\033[0m\n'
