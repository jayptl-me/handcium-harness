package turn

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/sysutil"
)

// The receipt: one small file written before the keys move, naming the chat
// and the message that was already there, cleared once the answer is read.
// If this process dies mid-turn the message is still in the chat and its
// answer still arrives; the receipt is the difference between "that answer
// is lost" and "here it is". Port of turn.py's receipt block, same JSON keys.

// ReceiptMaxAgeS drops receipts older than this on read.
const ReceiptMaxAgeS = 6 * 3600.0

// StateFile is the state.json this process really uses, set by the program.
// Without it receipts would land in whatever folder is open.
var StateFile string

// ReceiptDir is where receipts live. Default: "receipts" beside state.json
// (HANDCIUM_STATE_PATH's directory), as Python kept them beside turn.py.
func ReceiptDir() string {
	if d := os.Getenv("HANDCIUM_RECEIPTS_DIR"); d != "" {
		return d
	}
	state := os.Getenv("HANDCIUM_STATE_PATH")
	if state == "" {
		state = StateFile
	}
	if state == "" {
		state = "state.json"
	}
	dir := filepath.Dir(state)
	if dir == "" || dir == "." {
		return "receipts"
	}
	return filepath.Join(dir, "receipts")
}

// Receipt is one unfinished turn's memory. Tab is absent (nil, omitted) in
// the second write of a turn, exactly as Python leaves it out.
type Receipt struct {
	At        float64 `json:"at"`
	Site      string  `json:"site"`
	URL       string  `json:"url"`
	Tab       *int    `json:"tab,omitempty"`
	MessageID *string `json:"messageId"`
	Sent      string  `json:"sent"`
}

func sanitizeSession(session string) string {
	var b strings.Builder
	for _, ch := range session {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			b.WriteRune(ch)
		}
	}
	s := b.String()
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

// ReceiptPath is where one lane's unfinished turn is remembered, keyed by
// site and session: a Le Chat turn must not clear a ChatGPT receipt, and
// two lanes on one site must not overwrite each other.
func ReceiptPath(siteID, session string) string {
	name := siteID
	if safe := sanitizeSession(session); safe != "" {
		name += "-" + safe
	}
	return filepath.Join(ReceiptDir(), name+".json")
}

// ReceiptWrite stores one receipt atomically; failures are silent, as in
// Python: a receipt is a courtesy, never a reason to fail a turn.
func ReceiptWrite(data Receipt, siteID, session string) {
	target := ReceiptPath(siteID, session)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return
	}
	payload, err := json.MarshalIndent(data, "", " ")
	if err != nil {
		return
	}
	_ = sysutil.WriteFileAtomic(target, payload, 0o600)
}

// ReceiptClear drops one receipt.
func ReceiptClear(siteID, session string) {
	_ = os.Remove(ReceiptPath(siteID, session))
}

// ReceiptRead is the receipt for an unfinished turn, or nil; stale ones
// (older than ReceiptMaxAgeS) are dropped.
func ReceiptRead(siteID, session string) *Receipt {
	data, err := os.ReadFile(ReceiptPath(siteID, session))
	if err != nil {
		return nil
	}
	var r Receipt
	if json.Unmarshal(data, &r) != nil {
		return nil
	}
	if float64(time.Now().UnixMilli())/1000.0-r.At > ReceiptMaxAgeS {
		ReceiptClear(siteID, session)
		return nil
	}
	return &r
}
