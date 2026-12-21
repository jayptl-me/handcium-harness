#!/usr/bin/env bash
# Render light+dark PNGs of a local HTML page with cmd/choosershot on a remote
# Linux build host, copy the PNGs back, then clean up the remote workspace.
# usage: RUN-SCREENSHOTS-ON-VM.sh <ssh-host> [html-path]
set -u

VM="${1:?usage: RUN-SCREENSHOTS-ON-VM.sh <ssh-host> [html-path]}"
HTML="${2:-design/browser-chooser.html}"
HARNESS="${HARNESS:-$(cd "$(dirname "$0")" && pwd)}"
WS="handcium-shots-$$"
LIGHT="${LIGHT:-light.png}"
DARK="${DARK:-dark.png}"

echo "== copy to $VM:~/work/$WS =="
ssh -o ConnectTimeout=25 "$VM" "mkdir -p ~/work/$WS"
tar -C "$HARNESS" --exclude '.git' --exclude './bin' -cf - . | ssh -o ConnectTimeout=60 "$VM" "tar -C ~/work/$WS -xf -"

rem() { ssh -o ConnectTimeout=60 "$VM" "$1"; }

echo "== go build ./cmd/choosershot =="
rem "cd ~/work/$WS && go build -o choosershot ./cmd/choosershot"
BUILD_RC=$?
echo "EXIT=build rc=$BUILD_RC"

SHOT_RC=1
if [ "$BUILD_RC" -eq 0 ]; then
  echo "== run choosershot =="
  rem "cd ~/work/$WS && ./choosershot -html '$HTML' -out-light '$LIGHT' -out-dark '$DARK' -width 900 -height 1500"
  SHOT_RC=$?
  echo "EXIT=choosershot rc=$SHOT_RC"
fi

if [ "$SHOT_RC" -eq 0 ]; then
  scp -o ConnectTimeout=60 "$VM:~/work/$WS/$LIGHT" "$HARNESS/$LIGHT" && \
  scp -o ConnectTimeout=60 "$VM:~/work/$WS/$DARK" "$HARNESS/$DARK"
fi

echo "== cleanup =="
rem "rm -rf ~/work/$WS && echo cleaned"

[ "$BUILD_RC" -eq 0 ] && [ "$SHOT_RC" -eq 0 ]
