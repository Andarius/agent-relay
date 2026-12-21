#!/usr/bin/env bash
# DESCRIPTION: watch relay doorbell files and print one line per message; bodies stay in the relay
# USAGE: doorbell.sh [--once] [INBOX_DIR]   (default: ./.agent-inbox)
set -euo pipefail
shopt -s nullglob
once=0
if [[ "${1:-}" == "--once" ]]; then
  once=1
  shift
fi
dir=${1:-.agent-inbox}
mkdir -p "$dir"
while true; do
  found=0
  for f in "$dir"/*.json; do
    echo "relay: new message $(basename "$f" .json), call read_inbox"
    rm -f -- "$f"
    found=1
  done
  (( once && found )) && exit 0
  sleep 2
done
