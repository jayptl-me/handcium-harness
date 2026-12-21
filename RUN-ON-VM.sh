#!/usr/bin/env bash
# Copy handcium-harness to a remote Linux build host, run go build + go test,
# print real exit lines, and clean up the remote workspace.
# usage: RUN-ON-VM.sh <ssh-host>
set -u

VM="${1:?usage: RUN-ON-VM.sh <ssh-host>}"
HARNESS="${HARNESS:-$(cd "$(dirname "$0")" && pwd)}"
WS="handcium-harness-$$"
TEST_RUN="${TEST_RUN:-}"

echo "== copy to $VM:~/work/$WS =="
ssh -o ConnectTimeout=25 "$VM" "mkdir -p ~/work/$WS"
tar -C "$HARNESS" --exclude '.git' --exclude './bin' -cf - . | ssh -o ConnectTimeout=60 "$VM" "tar -C ~/work/$WS -xf -"

rem() { ssh -o ConnectTimeout=60 "$VM" "$1"; }

echo "== go build ./... =="
rem "cd ~/work/$WS && go build ./..."
BUILD_RC=$?
echo "EXIT=build rc=$BUILD_RC"

echo "== go test ./... =="
if [ -n "$TEST_RUN" ]; then
  rem "cd ~/work/$WS && go test -count=1 -run '$TEST_RUN' -timeout 300s ./..."
else
  rem "cd ~/work/$WS && go test -count=1 -timeout 300s ./..."
fi
TEST_RC=$?
echo "EXIT=test rc=$TEST_RC"

echo "== cleanup =="
rem "rm -rf ~/work/$WS && echo cleaned"

if [ "$BUILD_RC" -ne 0 ] || [ "$TEST_RC" -ne 0 ]; then
  exit 1
fi
exit 0
