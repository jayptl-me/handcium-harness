#!/usr/bin/env bash
# scaffold once: scp the harness tree + handcium (replace target) to the VM
# workspace, run go build + go test, print the real exit lines, clean up.
# usage: RUN-ON-VM.sh [vm]   (default devin-9824180d, the Devin VM with Go 1.27.3)
# The replace target ../handcium must exist on the VM beside the harness,
# so both trees travel inside one workspace dir.
#
# Unit 2 (rod): the rod tests download Chromium (~170MB -> 533MB on disk) on
# first run to ~/.cache/rod/browser on the VM; later runs reuse it. The
# download is a one-time VM cost, cached across runs (the workspace dir is
# cleaned, the rod browser cache is not). A fresh VM pays it once.
set -u

VM="${1:-devin-9824180d}"
HARNESS="/Users/you/Development/Projects/PersonalProjects/HandciumProject/handcium-harness"
HANDCIUM="/Users/you/Development/Projects/PersonalProjects/HandciumProject/handcium"
WS="handcium-unit3-$$"
TEST_RUN="${TEST_RUN:-}"

echo "== copy to $VM:~/work/$WS =="
ssh -o ConnectTimeout=25 "$VM" "mkdir -p ~/work/$WS/harness ~/work/$WS/handcium"
tar -C "$HARNESS" --exclude '.git' --exclude './receipts' -cf - . | ssh -o ConnectTimeout=60 "$VM" "tar -C ~/work/$WS/harness -xf -"
tar -C "$HANDCIUM" --exclude '.git' --exclude './store-2026-12-05' -cf - . | ssh -o ConnectTimeout=60 "$VM" "tar -C ~/work/$WS/handcium -xf -"

rem() { ssh -o ConnectTimeout=60 "$VM" "$1"; }

echo "== go build ./... =="
rem "cd ~/work/$WS/harness && ~/.local/go/bin/go build ./..."
BUILD_RC=$?
echo "EXIT=build rc=$BUILD_RC"

echo "== go test ./... =="
# 300s: the stub's 21s stream + rod's 21s poll + Chromium launch/download.
# First run on a fresh VM also downloads Chromium (~170MB).
if [ -n "$TEST_RUN" ]; then
  rem "cd ~/work/$WS/harness && ~/.local/go/bin/go test -count=1 -run '$TEST_RUN' -timeout 300s ./..."
else
  rem "cd ~/work/$WS/harness && ~/.local/go/bin/go test -count=1 -timeout 300s ./..."
fi
TEST_RC=$?
echo "EXIT=test rc=$TEST_RC"

echo "== cleanup =="
rem "rm -rf ~/work/$WS && echo cleaned"

if [ "$BUILD_RC" -ne 0 ] || [ "$TEST_RC" -ne 0 ]; then
  exit 1
fi
exit 0
