package journal

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

func str(s string) *string { return &s }

// chain sets PrevHash and Hash of entries[from:] as the store appends them.
func chain(t testing.TB, entries []Entry, from int) {
	t.Helper()
	if err := chainErr(entries, from); err != nil {
		t.Fatal(err)
	}
}

func chainErr(entries []Entry, from int) error {
	for i := from; i < len(entries); i++ {
		prev, err := Previous(entries[i].RunID, entries[:i])
		if err != nil {
			return err
		}
		h := Hash(entries[i], prev)
		entries[i].PrevHash, entries[i].Hash = str(Hex(prev)), str(Hex(h))
	}
	return nil
}

func clone(es []Entry) []Entry {
	out := make([]Entry, len(es))
	for i, e := range es {
		e.Payload = append([]byte(nil), e.Payload...)
		if e.TaskID != nil {
			e.TaskID = str(*e.TaskID)
		}
		if e.PrevHash != nil {
			e.PrevHash = str(*e.PrevHash)
		}
		if e.Hash != nil {
			e.Hash = str(*e.Hash)
		}
		out[i] = e
	}
	return out
}

var golden = Entry{Seq: 42, RunID: "20261213-115727-d37314", TaskID: str("impl"), Type: "task.succeeded",
	Payload: []byte(`{"attempt":1,"from":"running","to":"succeeded"}`), At: "2026-12-13T11:57:27.000000000Z"}

// Golden vectors: the serialization is a stored format; a change here
// makes every saved head unverifiable. The values were checked against an
// independent implementation of the D1/D2 encoding.
func TestGoldenVectors(t *testing.T) {
	g := Genesis(golden.RunID)
	run := golden
	run.TaskID = nil
	old := golden
	old.Seq = 7
	for name, c := range map[string]struct{ got, want string }{
		"genesis":   {Hex(g), "ed836aee54b25fbaef312d1aef7ea243279ba978183593d8e9e53dcbf2e596f2"},
		"event":     {Hex(Hash(golden, g)), "e08ca1e2d26001d0d9d4665ba82718f773fdda193fd157bbde72837ee9d2bc0c"},
		"run event": {Hex(Hash(run, g)), "f9986e243369db695ad3377edc2a144adbdec96d7309c6d6b2b428793e56220d"},
		"seal":      {Hex(Seal(golden.RunID, []Entry{old, run})), "d776540209de7e91caac0f8bd203a80b50059f3100db999bd9c5b18580819474"},
	} {
		if c.got != c.want {
			t.Errorf("%s = %s, want %s", name, c.got, c.want)
		}
	}
}

func TestSerializationIsUnambiguous(t *testing.T) {
	g := Genesis("r")
	base := Entry{Seq: 1, RunID: "r", Type: "ab", Payload: []byte("c"), At: "t"}
	shifted := base
	shifted.Type, shifted.Payload = "a", []byte("bc")
	if Hash(base, g) == Hash(shifted, g) {
		t.Error("field boundary shift gives the same hash")
	}
	empty := base
	empty.TaskID = str("")
	if Hash(base, g) == Hash(empty, g) {
		t.Error("NULL task and empty task give the same hash")
	}
	other := base
	other.RunID = "s"
	if Hash(base, g) == Hash(other, g) {
		t.Error("same fields in two runs give the same hash")
	}
	if Genesis("r") == Genesis("s") {
		t.Error("genesis of two runs is the same")
	}
	if Seal("r", nil) == Genesis("r") {
		t.Error("seal over no events equals the genesis")
	}
	reseq := base
	reseq.Seq = 2
	if Hash(base, g) == Hash(reseq, g) {
		t.Error("seq is not hashed")
	}
}

func TestParseHex(t *testing.T) {
	h := Hex(Genesis("r"))
	if _, ok := ParseHex(h); !ok {
		t.Error("valid hash rejected")
	}
	for _, bad := range []string{h[:63], h + "0", strings.ToUpper(h), "g" + h[1:]} {
		if _, ok := ParseHex(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestPreviousGap(t *testing.T) {
	es := journal(rand.New(rand.NewSource(1)), "r", 4, 0)
	es[3].PrevHash, es[3].Hash = nil, nil
	if _, err := Previous("r", es); err == nil || !strings.Contains(err.Error(), "no hash after chained events") {
		t.Fatalf("err = %v", err)
	}
}

func TestUnchained(t *testing.T) {
	r := Verify(journal(rand.New(rand.NewSource(2)), "r", 5, 5))
	if !r.Unchained() || r.OK() || r.Total != 5 || r.Old != 5 || r.Head != "" {
		t.Fatalf("report = %+v", r)
	}
	if r := Verify(nil); !r.Unchained() {
		t.Fatalf("empty journal = %+v", r)
	}
}

// journal returns n random events of run id, the first old of them
// written before chaining. Seqs have gaps of at least 2, as a run's seqs
// do when other runs write.
func journal(rng *rand.Rand, run string, n, old int) []Entry {
	es := make([]Entry, n)
	seq := int64(rng.Intn(1000) + 1)
	types := []string{"run.created", "task.running", "task.succeeded", "task.failed", "run.limits", "run.landed"}
	for i := range es {
		e := Entry{Seq: seq, RunID: run, Type: types[rng.Intn(len(types))],
			At: fmt.Sprintf("2026-12-13T11:%02d:%02d.%09dZ", rng.Intn(60), rng.Intn(60), rng.Intn(1e9))}
		switch rng.Intn(3) {
		case 0:
		case 1:
			e.TaskID = str("")
		default:
			e.TaskID = str(fmt.Sprintf("t%d", rng.Intn(5)))
		}
		e.Payload = make([]byte, rng.Intn(40))
		rng.Read(e.Payload)
		e.Payload = append(e.Payload, byte(i), byte(i>>8)) // distinct payloads
		es[i] = e
		seq += int64(2 + rng.Intn(3))
	}
	if err := chainErr(es, old); err != nil {
		panic(err)
	}
	return es
}

func wantBreak(t *testing.T, name string, r Report, seq int64, k Kind) {
	t.Helper()
	if r.Break == nil {
		t.Fatalf("%s: chain verifies, want %s break at seq %d", name, k, seq)
	}
	if r.Break.Seq != seq || r.Break.Kind != k {
		t.Fatalf("%s: break %+v, want %s at seq %d", name, *r.Break, k, seq)
	}
}

func TestVerifyProperties(t *testing.T) {
	rng := rand.New(rand.NewSource(20261213))
	for round := 0; round < 1200; round++ {
		n := 1 + rng.Intn(200)
		old := 0
		if rng.Intn(2) == 0 {
			old = rng.Intn(n) // at least one chained event
		}
		es := journal(rng, "run-a", n, old)
		chained := n - old
		r := Verify(es)
		if !r.OK() || r.Total != n || r.Old != old || r.Chained != chained || r.Head != *es[n-1].Hash {
			t.Fatalf("round %d: untouched journal: %+v", round, r)
		}
		if old > 0 && r.SealSeq != es[old].Seq {
			t.Fatalf("round %d: seal seq %d", round, r.SealSeq)
		}
		if pos, ok := r.Find(*es[old].Hash); !ok || pos != old+1 {
			t.Fatalf("round %d: Find first chained = %d %v", round, pos, ok)
		}
		name := func(s string) string { return fmt.Sprintf("round %d (n=%d old=%d): %s", round, n, old, s) }
		i := old + rng.Intn(chained) // a chained event

		// Edit one field of a chained event.
		for _, edit := range []func(*Entry){
			func(e *Entry) { e.Payload = append(e.Payload, 'x') },
			func(e *Entry) { e.Type += "x" },
			func(e *Entry) {
				if e.TaskID == nil {
					e.TaskID = str("")
				} else {
					e.TaskID = nil
				}
			},
			func(e *Entry) { e.At += "0" },
			func(e *Entry) { e.Seq-- }, // seqs have gaps: order kept
		} {
			x := clone(es)
			edit(&x[i])
			wantBreak(t, name("edit"), Verify(x), x[i].Seq, KindContent)
		}

		if chained >= 2 {
			// Delete a chained event that has a successor (middle or first chained).
			j := old + rng.Intn(chained-1)
			x := append(clone(es[:j]), clone(es[j+1:])...)
			wantBreak(t, name("delete"), Verify(x), es[j+1].Seq, KindLink)
			x = append(clone(es[:old]), clone(es[old+1:])...)
			wantBreak(t, name("delete first chained"), Verify(x), es[old+1].Seq, KindLink)

			// Swap the contents of two chained events.
			a, b := old+rng.Intn(chained), old+rng.Intn(chained)
			if a != b {
				if a > b {
					a, b = b, a
				}
				x = clone(es)
				x[a].Payload, x[b].Payload = x[b].Payload, x[a].Payload
				x[a].Type, x[b].Type = x[b].Type, x[a].Type
				wantBreak(t, name("swap contents"), Verify(x), es[a].Seq, KindContent)
				// Swap seqs: the rows trade places in seq order.
				x = clone(es)
				x[a], x[b] = x[b], x[a]
				x[a].Seq, x[b].Seq = es[a].Seq, es[b].Seq
				wantBreak(t, name("swap seqs"), Verify(x), es[a].Seq, KindContent)
			}

			// Insert a forged event with a correct hash over its predecessor.
			j = old + rng.Intn(chained-1)
			f := Entry{Seq: es[j].Seq + 1, RunID: "run-a", Type: "task.succeeded", Payload: []byte(`{}`), At: es[j].At}
			p, _ := ParseHex(*es[j].Hash)
			f.PrevHash, f.Hash = str(*es[j].Hash), str(Hex(Hash(f, p)))
			x = append(append(clone(es[:j+1]), f), clone(es[j+1:])...)
			wantBreak(t, name("insert"), Verify(x), es[j+1].Seq, KindLink)

			// NULL the hashes of the first m chained events: they turn into
			// "old" events, and the seal no longer matches.
			m := 1 + rng.Intn(chained-1)
			x = clone(es)
			for k := old; k < old+m; k++ {
				x[k].PrevHash, x[k].Hash = nil, nil
			}
			wantBreak(t, name("null first chained"), Verify(x), es[old+m].Seq, KindLink)

			// NULL a later event's hashes: a gap.
			j = old + 1 + rng.Intn(chained-1)
			x = clone(es)
			x[j].PrevHash, x[j].Hash = nil, nil
			wantBreak(t, name("null later"), Verify(x), es[j].Seq, KindGap)

			// Truncate the tail: verifies with an earlier head.
			cut := 1 + rng.Intn(chained-1)
			x = clone(es[:n-cut])
			tr := Verify(x)
			if !tr.OK() || tr.Head != *es[n-cut-1].Hash {
				t.Fatalf("%s: %+v", name("truncate"), tr)
			}
			if _, ok := tr.Find(r.Head); ok {
				t.Fatalf("%s: saved head found after truncation", name("truncate"))
			}
		}

		// Copy an event from another run in place of one of this run's.
		other := journal(rng, "run-b", n, old)
		x := clone(es)
		c := clone(other[i : i+1])[0]
		c.RunID, c.Seq = "run-a", es[i].Seq
		x[i] = c
		wantBreak(t, name("copy from other run"), Verify(x), es[i].Seq, KindContent)

		// Malformed hash.
		x = clone(es)
		x[i].Hash = str(strings.ToUpper(*x[i].Hash))
		wantBreak(t, name("malformed"), Verify(x), es[i].Seq, KindMalformed)

		// Edit an old event after the seal.
		if old > 0 {
			x = clone(es)
			k := rng.Intn(old)
			x[k].Payload = append(x[k].Payload, 'x')
			wantBreak(t, name("edit old"), Verify(x), es[old].Seq, KindLink)
			x = append(clone(es[:old-1]), clone(es[old:])...)
			wantBreak(t, name("delete old"), Verify(x), es[old].Seq, KindLink)
		}

		// A forger recomputes the chain after an edit: it verifies, but a
		// saved head is not found.
		x = clone(es)
		x[i].Payload = append(x[i].Payload, 'x')
		chain(t, x, i)
		fr := Verify(x)
		if !fr.OK() {
			t.Fatalf("%s: %+v", name("recompute"), fr)
		}
		if _, ok := fr.Find(r.Head); ok {
			t.Fatalf("%s: saved head found after a full recompute", name("recompute"))
		}
	}
}

func TestBreakMessages(t *testing.T) {
	es := journal(rand.New(rand.NewSource(3)), "r", 6, 2)
	x := clone(es)
	x[0].Payload = append(x[0].Payload, 'x')
	r := Verify(x)
	if r.Break == nil || !strings.Contains(r.Break.Detail, "seal of the 2 events before chaining") ||
		!strings.Contains(r.Break.Detail, "events before chaining changed") {
		t.Fatalf("break = %+v", r.Break)
	}
	x = append(clone(es[:3]), clone(es[4:])...)
	r = Verify(x)
	if r.Break == nil || !strings.Contains(r.Break.Detail, fmt.Sprintf("does not link to event seq %d", es[2].Seq)) {
		t.Fatalf("break = %+v", r.Break)
	}
	x = clone(es)
	x[3].Payload = append(x[3].Payload, 'x')
	r = Verify(x)
	if r.Break == nil || !strings.Contains(r.Break.String(), "does not match its hash") {
		t.Fatalf("break = %+v", r.Break)
	}
}
