//go:build unix

package serve

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Ack is what `gogol resume --ack-file` writes, once: whether
// it took the operator's decisions, or why it refused before applying any.
type Ack struct {
	// Decision is AckAccepted or AckRefused.
	Decision string `json:"decision"`
	// Reason is the refusal's code (Refusal* constants); empty when
	// accepted.
	Reason string `json:"reason,omitempty"`
	// Message is what resume said about the refusal.
	Message string `json:"message,omitempty"`
	// JournalSeq and JournalHead name the last decision's event when
	// accepted, and the run's journal head when refused (absent when the
	// run could not be read).
	JournalSeq  int64  `json:"journal_seq,omitempty"`
	JournalHead string `json:"journal_head,omitempty"`
}

// Decisions an Ack records.
const (
	AckAccepted = "accepted"
	AckRefused  = "refused"
)

// Reasons of a refusal.
const (
	RefusalRunOwned    = "run_owned"
	RefusalStaleState  = "stale_state"
	RefusalBadDecision = "bad_decision"
	RefusalPruned      = "pruned"
	RefusalNotFound    = "not_found"
	RefusalError       = "error"
)

// maxAckMessage caps the message an Ack carries.
const maxAckMessage = 4096

// WriteAck writes a to path once: atomically, durably and readable by its
// owner only.
func WriteAck(path string, a Ack) error {
	if len(a.Message) > maxAckMessage {
		a.Message = a.Message[:maxAckMessage]
	}
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	// Never over another file: an acknowledgement found there would be
	// another resume's.
	return writeFile(path, append(b, '\n'), false)
}

// ReadAck reads an acknowledgement; ok is false when there is none yet.
func ReadAck(path string) (a Ack, ok bool, err error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return Ack{}, false, nil
	}
	if err != nil {
		return Ack{}, false, err
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return Ack{}, false, fmt.Errorf("acknowledgement %s: %w", path, err)
	}
	if a.Decision != AckAccepted && a.Decision != AckRefused {
		return Ack{}, false, fmt.Errorf("acknowledgement %s: unknown decision %q", path, a.Decision)
	}
	return a, true, nil
}

// writeDurable replaces path with b through a temporary file in the same
// directory (mode 0600), synced before the rename, and syncs the directory
// after it, so the file is either absent or whole, also after a power loss.
func writeDurable(path string, b []byte) error { return writeFile(path, b, true) }

// writeFile is writeDurable; without replace, it fails with fs.ErrExist
// when path exists, by linking the temporary file instead of renaming it.
func writeFile(path string, b []byte, replace bool) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after the rename; the extra name after a link
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if replace {
		err = os.Rename(tmp, path)
	} else {
		err = os.Link(tmp, path)
	}
	if err != nil {
		return err
	}
	return syncDir(dir)
}

// syncDir makes the directory entries of dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
