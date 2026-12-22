#!/bin/sh
# Makes the fixture repository of the replay-claude cassette in DIR: the
# files of replay-claude-repo/ in a git repository with one commit whose id
# is always the same, whatever the machine, the user's git configuration or
# the environment. The cassette's base commit is that id.
#
# usage: make-replay-repo.sh DIR      (DIR must not exist or be empty)
# prints the commit id
set -eu

if [ $# -ne 1 ] || [ -z "$1" ]; then
	echo "usage: $0 DIR" >&2
	exit 2
fi
src=$(cd "$(dirname "$0")/replay-claude-repo" && pwd)
if [ -e "$1" ] && { [ ! -d "$1" ] || [ -n "$(ls -A "$1")" ]; }; then
	echo "$0: $1 exists and is not an empty directory" >&2
	exit 2
fi
mkdir -p "$1"
dst=$(cd "$1" && pwd)

# The files, with fixed modes: the mode is part of a git tree.
(cd "$src" && find . -type f | LC_ALL=C sort) | while IFS= read -r f; do
	mkdir -p "$dst/$(dirname "$f")"
	cp "$src/$f" "$dst/$f"
	chmod 644 "$dst/$f"
done

# git with nothing of the caller's environment or configuration: no
# GIT_DIR, GIT_WORK_TREE, GIT_INDEX_FILE, GIT_TEMPLATE_DIR or GIT_CONFIG_*
# of a parent process, no user or system configuration, a fixed identity
# and date.
g() {
	env -i PATH="$PATH" HOME=/nonexistent LC_ALL=C TZ=UTC \
		GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null GIT_CONFIG_NOSYSTEM=1 \
		GIT_AUTHOR_NAME=gogol GIT_AUTHOR_EMAIL=gogol@example.invalid \
		GIT_AUTHOR_DATE='2026-12-16T00:00:00+0000' \
		GIT_COMMITTER_NAME=gogol GIT_COMMITTER_EMAIL=gogol@example.invalid \
		GIT_COMMITTER_DATE='2026-12-16T00:00:00+0000' \
		git -C "$dst" "$@"
}
g init -q --template= --object-format=sha1 -b main
g -c core.autocrlf=false -c core.fileMode=true add -A
g -c commit.gpgsign=false commit -q -m "Fixture repository of the replay-claude cassette"
g rev-parse HEAD
