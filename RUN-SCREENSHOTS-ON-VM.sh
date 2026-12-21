#!/usr/bin/env bash
# Render light+dark PNGs of design/2026-12-11-browser-chooser.html with
# cmd/choosershot on the VM (rod Chromium cached in ~/.cache/rod there),
# copy the PNGs back to this Mac folder, then clean the VM workspace.
# Same copy pattern as RUN-ON-VM.sh (harness + handcium side by side,
# because go.mod's replace => ../handcium must resolve on the VM).
# usage: RUN-SCREENSHOTS-ON-VM.sh [vm]   (default devin-9824180d)
set -u

VM="${1:-devin-9824180d}"
HARNESS="/Users/you/Development/Projects/PersonalProjects/HandciumProject/handcium-harness"
HANDCIUM="/Users/you/Development/Projects/PersonalProjects/HandciumProject/handcium"
WS="handcium-shots-$$"
LIGHT="design/2026-12-11-browser-chooser-light.png"
DARK="design/2026-12-11-browser-chooser-dark.png"

echo "== copy to $VM:~/work/$WS =="
ssh -o ConnectTimeout=25 "$VM" "mkdir -p ~/work/$WS/harness ~/work/$WS/handcium"
tar -C "$HARNESS" --exclude '.git' --exclude './receipts' -cf - . | ssh -o ConnectTimeout=60 "$VM" "tar -C ~/work/$WS/harness -xf -"
tar -C "$HANDCIUM" --exclude '.git' --exclude './store-2026-12-05' -cf - . | ssh -o ConnectTimeout=60 "$VM" "tar -C ~/work/$WS/handcium -xf -"

rem() { ssh -o ConnectTimeout=60 "$VM" "$1"; }

echo "== go build ./cmd/choosershot =="
rem "cd ~/work/$WS/harness && ~/.local/go/bin/go build -o choosershot ./cmd/choosershot"
BUILD_RC=$?
echo "EXIT=build rc=$BUILD_RC"

SHOT_RC=1
SIZE_RC=1
SCP_RC=1
if [ "$BUILD_RC" -eq 0 ]; then
  echo "== run choosershot =="
  rem "cd ~/work/$WS/harness && ./choosershot -html design/2026-12-11-browser-chooser.html -out-light $LIGHT -out-dark $DARK -width 900 -height 1500"
  SHOT_RC=$?
  echo "EXIT=choosershot rc=$SHOT_RC"

  echo "== PNG sizes on VM =="
  rem "ls -l ~/work/$WS/harness/$LIGHT ~/work/$WS/harness/$DARK && sha256sum ~/work/$WS/harness/$LIGHT ~/work/$WS/harness/$DARK"
  SIZE_RC=$?
  echo "EXIT=sizes rc=$SIZE_RC"
fi

if [ "$SHOT_RC" -eq 0 ]; then
  echo "== copy PNGs back =="
  scp -o ConnectTimeout=60 "$VM:~/work/$WS/harness/$LIGHT" "$HARNESS/$LIGHT"
  SCP1_RC=$?
  scp -o ConnectTimeout=60 "$VM:~/work/$WS/harness/$DARK" "$HARNESS/$DARK"
  SCP2_RC=$?
  echo "EXIT=scp-light rc=$SCP1_RC"
  echo "EXIT=scp-dark rc=$SCP2_RC"
  if [ "$SCP1_RC" -eq 0 ] && [ "$SCP2_RC" -eq 0 ]; then
    SCP_RC=0
  fi
fi

echo "== cleanup =="
rem "rm -rf ~/work/$WS && echo cleaned"

if [ "$BUILD_RC" -ne 0 ] || [ "$SHOT_RC" -ne 0 ] || [ "$SIZE_RC" -ne 0 ] || [ "$SCP_RC" -ne 0 ]; then
  exit 1
fi
exit 0
