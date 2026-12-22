#!/bin/sh
# Manual check of gogol against the real agent CLIs. See README.md here.
# Usage: examples/verify/run.sh [claude|codex|agent|all] [out-dir]
# Runs from the repository root; spends real money (at most ~$2 with claude).
set -u
what=${1:-all}
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
out=${2:-"${TMPDIR:-/tmp}/gogol-verify-$(date +%Y%m%d-%H%M%S)"}
mkdir -p "$out" || exit 2
out=$(cd "$out" && pwd)
state="$out/state"
gogol="$out/gogol"

echo "Building gogol into $gogol"
(cd "$root" && go build -o "$gogol" ./cmd/gogol) || exit 2
{
  echo "date: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "gogol commit: $(git -C "$root" rev-parse --short HEAD)"
  command -v claude >/dev/null && echo "claude: $(claude --version 2>&1 | head -1)"
  command -v codex >/dev/null && echo "codex: $(codex --version 2>&1 | head -1)"
} > "$out/versions.txt"
cat "$out/versions.txt"

# run_wf NAME WORKFLOW WORKDIR TASK: runs a workflow and saves status, logs
# of every attempt and the raw agent output of every attempt.
run_wf() {
  name=$1 wf=$2 dir=$3 task=$4
  echo
  echo "=== $name ==="
  mkdir -p "$out/$name"
  (cd "$dir" && "$gogol" run "$wf" --state-dir "$state") > "$out/$name/run.txt" 2>&1
  echo "exit code: $?" >> "$out/$name/run.txt"
  cat "$out/$name/run.txt"
  id=$(sed -n 's/^Run \([^ ]*\) started.*/\1/p' "$out/$name/run.txt" | head -1)
  [ -n "$id" ] || { echo "no run id; see $out/$name/run.txt"; return; }
  "$gogol" status "$id" --state-dir "$state" > "$out/$name/status.txt" 2>&1
  cat "$out/$name/status.txt"
  n=1
  while "$gogol" logs "$id" "$task" --attempt "$n" --state-dir "$state" > "$out/$name/logs.$n.txt" 2>&1; do
    n=$((n + 1))
  done
  rm -f "$out/$name/logs.$n.txt"
  cp "$state/runs/$id/logs/$task".*.stdout.log "$out/$name/" 2>/dev/null
  cp -R "$state/runs/$id/artifacts/$task" "$out/$name/artifacts" 2>/dev/null
  ls "$dir" > "$out/$name/workdir-files.txt"
  for f in codeword.txt recall.txt bash-ran.txt first.txt second.txt; do
    [ -e "$dir/$f" ] && { echo "--- $f"; cat "$dir/$f"; echo; }
  done > "$out/$name/workdir-contents.txt"
}

case $what in agent|all)
  # The example as documented, from the repository root.
  run_wf agent "$root/examples/agent.yaml" "$root" summarize ;;
esac
case $what in claude|all)
  mkdir -p "$out/work-claude"
  run_wf claude "$here/claude-continue.yaml" "$out/work-claude" remember ;;
esac
case $what in codex|all)
  # Codex refuses to run outside a git repository unless the directory is
  # trusted in ~/.codex/config.toml, which the runner ignores on purpose.
  mkdir -p "$out/work-codex" && git -C "$out/work-codex" init -q
  run_wf codex "$here/codex-continue.yaml" "$out/work-codex" remember ;;
esac

echo
echo "Done. Everything is in: $out"
echo "Send that path back to the gogol session for analysis."
