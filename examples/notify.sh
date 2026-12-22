#!/bin/sh
# A desktop notification for gogol's execution.notify (see
# examples/notify.yaml): osascript on macOS, notify-send on Linux, else a
# line on stderr, which gogol keeps in the notification's log.
#
# gogol gives the change in GOGOL_* variables: GOGOL_SUBJECT (task or run),
# GOGOL_RUN_ID, GOGOL_TASK_ID (empty for the run), GOGOL_STATE,
# GOGOL_PREVIOUS_STATE, GOGOL_REASON, GOGOL_WORKFLOW, GOGOL_EVENT_SEQ and
# GOGOL_EVENT_AT.
title="gogol: $GOGOL_WORKFLOW"
if [ "$GOGOL_SUBJECT" = run ]; then
	message="run $GOGOL_RUN_ID $GOGOL_STATE"
else
	message="task $GOGOL_TASK_ID $GOGOL_STATE"
fi
if [ -n "$GOGOL_REASON" ]; then
	message="$message: $GOGOL_REASON"
fi

if command -v osascript >/dev/null 2>&1; then
	# The text goes in as arguments, never into the script: nothing to quote.
	exec osascript -e 'on run argv' \
		-e 'display notification (item 2 of argv) with title (item 1 of argv)' \
		-e 'end run' "$title" "$message"
elif command -v notify-send >/dev/null 2>&1; then
	exec notify-send -- "$title" "$message"
else
	printf '%s: %s\n' "$title" "$message" >&2
fi
