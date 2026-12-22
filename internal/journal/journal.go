// Package journal computes and verifies the hash chain over a run's event
// journal.
//
// Every event is hashed with SHA-256 over a fixed, length-prefixed,
// versioned serialization of its stored columns and the previous event's
// hash. The first chained event of a run links to the run's genesis value,
// or, for a run whose first events were written before chaining, to a seal
// over the genesis and those events. The package knows nothing of SQL: the
// store reads the raw rows and hands them over as Entry values.
package journal

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
)

// Tags that start every hashed serialization. Distinct tags keep an event
// hash, a genesis value and a seal from ever being equal.
const (
	tagEvent   = "gogol-journal-v1\n"
	tagGenesis = "gogol-journal-v1 genesis\n"
	tagSeal    = "gogol-journal-v1 seal\n"
)

// Entry is one stored event row, as stored: nothing is parsed or
// normalized.
type Entry struct {
	Seq     int64
	RunID   string
	TaskID  *string // nil: NULL
	Type    string
	Payload []byte // the payload column's bytes
	At      string // the at column's text
	// PrevHash and Hash are the stored hex values; nil: NULL.
	PrevHash *string
	Hash     *string
}

// unhashed reports whether the row carries neither hash.
func (e Entry) unhashed() bool { return e.PrevHash == nil && e.Hash == nil }

func putLen(b []byte, n int) []byte { return binary.BigEndian.AppendUint64(b, uint64(n)) }

func putBytes(b, v []byte) []byte { return append(putLen(b, len(v)), v...) }

// Genesis returns the value the first chained event of a run links to when
// the run has no events from before chaining.
func Genesis(runID string) [32]byte {
	b := putBytes([]byte(tagGenesis), []byte(runID))
	return sha256.Sum256(b)
}

// encode is the D1 serialization of e with prev as the previous hash.
func encode(e Entry, prev [32]byte) []byte {
	b := make([]byte, 0, len(tagEvent)+len(e.RunID)+len(e.Type)+len(e.Payload)+len(e.At)+96)
	b = append(b, tagEvent...)
	b = putBytes(b, []byte(e.RunID))
	b = binary.BigEndian.AppendUint64(b, uint64(e.Seq))
	if e.TaskID == nil {
		b = append(b, 0x00)
	} else {
		b = append(b, 0x01)
		b = putBytes(b, []byte(*e.TaskID))
	}
	b = putBytes(b, []byte(e.Type))
	b = putBytes(b, e.Payload)
	b = putBytes(b, []byte(e.At))
	return append(b, prev[:]...)
}

// Hash returns the hash of e chained to prev. The stored PrevHash and Hash
// of e are ignored.
func Hash(e Entry, prev [32]byte) [32]byte { return sha256.Sum256(encode(e, prev)) }

// Seal returns the value the first chained event of a run links to when the
// run's journal starts with events written before chaining (olds, in seq
// order): a hash over the genesis and each old event's hash computed with
// 32 zero bytes as its previous hash.
func Seal(runID string, olds []Entry) [32]byte {
	g := Genesis(runID)
	b := append([]byte(tagSeal), g[:]...)
	b = putLen(b, len(olds))
	var zero [32]byte
	for _, e := range olds {
		h := Hash(e, zero)
		b = append(b, h[:]...)
	}
	return sha256.Sum256(b)
}

// Hex is the stored form of a hash: 64 lowercase hex digits.
func Hex(h [32]byte) string { return hex.EncodeToString(h[:]) }

// ParseHex decodes a stored hash; ok is false unless s is exactly 64
// lowercase hex digits.
func ParseHex(s string) (h [32]byte, ok bool) {
	if len(s) != 64 {
		return h, false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return h, false
		}
	}
	if _, err := hex.Decode(h[:], []byte(s)); err != nil {
		return h, false
	}
	return h, true
}

// Previous returns the previous hash for the next event appended to a run
// whose journal is entries (in seq order): the genesis for an empty
// journal, the last event's hash, or the seal over the events when none is
// hashed. It fails on a gap (the last event unhashed after a hashed one) or
// a malformed last hash, which appending would hide.
func Previous(runID string, entries []Entry) ([32]byte, error) {
	if len(entries) == 0 {
		return Genesis(runID), nil
	}
	last := entries[len(entries)-1]
	if last.Hash != nil {
		h, ok := ParseHex(*last.Hash)
		if !ok {
			return h, fmt.Errorf("event seq %d has a malformed hash", last.Seq)
		}
		return h, nil
	}
	for _, e := range entries {
		if e.Hash != nil || e.PrevHash != nil {
			return [32]byte{}, fmt.Errorf("event seq %d has no hash after chained events", last.Seq)
		}
	}
	return Seal(runID, entries), nil
}

// Kind names what the first failed check found.
type Kind string

// Kinds of breaks.
const (
	KindGap       Kind = "gap"       // an unhashed event after chained events
	KindMalformed Kind = "malformed" // a stored hash that is not 64 lowercase hex digits
	KindContent   Kind = "content"   // the event does not match its hash
	KindLink      Kind = "link"      // the event does not link to its predecessor
)

// Break is the first broken link of a chain.
type Break struct {
	Seq    int64
	Type   string
	TaskID string // "" for a run-level event
	Kind   Kind
	Detail string // what differs, in words
}

func (b *Break) String() string {
	where := b.Type
	if b.TaskID != "" {
		where += ", task " + b.TaskID
	}
	return fmt.Sprintf("seq %d (%s): %s", b.Seq, where, b.Detail)
}

// Report is the result of verifying a run's journal.
type Report struct {
	Total   int    // events
	Old     int    // leading events written before chaining
	Chained int    // events after them
	Head    string // hash of the last chained event ("" if none)
	// SealSeq is the seq of the first chained event when Old > 0.
	SealSeq int64
	Break   *Break // nil: the chain verifies
	hashes  map[string]int
}

// OK reports whether there is at least one chained event and the chain
// verifies.
func (r Report) OK() bool { return r.Break == nil && r.Chained > 0 }

// Unchained reports whether the journal has no chained event at all.
func (r Report) Unchained() bool { return r.Break == nil && r.Chained == 0 }

// Find returns the 1-based position among all events of the chained event
// whose hash is h (lowercase hex); ok is false when no event of the
// verified chain has it. A broken chain finds nothing.
func (r Report) Find(h string) (pos int, ok bool) {
	if r.Break != nil {
		return 0, false
	}
	pos, ok = r.hashes[h]
	return pos, ok
}

// Verify recomputes the chain of a run's journal (entries in seq order, all
// of one run) and reports the first break, if any.
func Verify(entries []Entry) Report {
	r := Report{Total: len(entries), hashes: map[string]int{}}
	for r.Old < len(entries) && entries[r.Old].unhashed() {
		r.Old++
	}
	if r.Old == len(entries) {
		return r
	}
	runID := entries[0].RunID
	expected := Genesis(runID)
	what := "the run's genesis"
	if r.Old > 0 {
		expected = Seal(runID, entries[:r.Old])
		what = fmt.Sprintf("the seal of the %d events before chaining", r.Old)
		r.SealSeq = entries[r.Old].Seq
	}
	for i := r.Old; i < len(entries); i++ {
		e := entries[i]
		brk := func(k Kind, detail string) Report {
			task := ""
			if e.TaskID != nil {
				task = *e.TaskID
			}
			r.Break = &Break{Seq: e.Seq, Type: e.Type, TaskID: task, Kind: k, Detail: detail}
			r.Head, r.hashes = "", nil
			return r
		}
		if e.Hash == nil || e.PrevHash == nil {
			return brk(KindGap, fmt.Sprintf("event seq %d has no hash after chained events", e.Seq))
		}
		h, ok1 := ParseHex(*e.Hash)
		p, ok2 := ParseHex(*e.PrevHash)
		if !ok1 || !ok2 {
			return brk(KindMalformed, fmt.Sprintf("event seq %d has a malformed hash", e.Seq))
		}
		if Hash(e, p) != h {
			return brk(KindContent, fmt.Sprintf("event seq %d (type %s) does not match its hash: changed after it was written", e.Seq, e.Type))
		}
		if p != expected {
			why := "an event was removed, inserted or moved before it"
			if i == r.Old && r.Old > 0 {
				why += ", or the events before chaining changed"
			}
			return brk(KindLink, fmt.Sprintf("event seq %d does not link to %s: %s", e.Seq, what, why))
		}
		expected = h
		what = fmt.Sprintf("event seq %d", e.Seq)
		r.Chained++
		r.Head = *e.Hash
		r.hashes[*e.Hash] = i + 1
	}
	return r
}

// Continues checks that entries (a run's events from seq on, in seq order)
// start with the event seq whose stored hash is head and whose content still
// matches it, and that every later event is chained to the one before it.
// The store uses it when a run's last hash is not the head it last wrote
// itself: another gogol process may have appended in between, but a rewrite
// or truncation of the events up to that head is refused.
func Continues(entries []Entry, seq int64, head string) error {
	if len(entries) == 0 || entries[0].Seq != seq {
		return fmt.Errorf("event seq %d, the head this process last wrote, is no longer in the journal", seq)
	}
	expected, ok := ParseHex(head)
	if !ok {
		return fmt.Errorf("malformed head %q", head)
	}
	for i, e := range entries {
		if e.Hash == nil || e.PrevHash == nil {
			return fmt.Errorf("event seq %d has no hash after chained events", e.Seq)
		}
		h, ok1 := ParseHex(*e.Hash)
		p, ok2 := ParseHex(*e.PrevHash)
		if !ok1 || !ok2 {
			return fmt.Errorf("event seq %d has a malformed hash", e.Seq)
		}
		if Hash(e, p) != h {
			return fmt.Errorf("event seq %d (type %s) does not match its hash: changed after it was written", e.Seq, e.Type)
		}
		if i == 0 {
			if h != expected {
				return fmt.Errorf("event seq %d no longer has the hash this process wrote: the journal was rewritten", e.Seq)
			}
			continue
		}
		if p != expected {
			return fmt.Errorf("event seq %d does not link to event seq %d", e.Seq, entries[i-1].Seq)
		}
		expected = h
	}
	return nil
}
