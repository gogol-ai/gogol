package engine

import (
	"reflect"
	"testing"
	"time"
	"unsafe"

	"github.com/gogol-ai/gogol/internal/engine/rules"
)

// fill sets every field reachable from v to a value that is not zero, so
// that a field a conversion forgets is seen.
func fill(v reflect.Value) {
	if v.Type() == reflect.TypeOf(time.Time{}) {
		v.Set(reflect.ValueOf(time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)))
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1.5)
	case reflect.Pointer:
		p := reflect.New(v.Type().Elem())
		fill(p.Elem())
		v.Set(p)
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 1, 1)
		fill(s.Index(0))
		v.Set(s)
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		k, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(k)
		fill(e)
		m.SetMapIndex(k, e)
		v.Set(m)
	case reflect.Struct:
		for i := range v.NumField() {
			f := v.Field(i)
			fill(reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem())
		}
	}
}

// A judgement holds every field of a result the finish reads: the result
// rebuilt from its stored bytes equals the one it was made from, except
// the reply and the scanned trees, which the finish does not read.
func TestJudgementRoundTrip(t *testing.T) {
	t.Parallel()
	var wr workerResult
	fill(reflect.ValueOf(&wr).Elem())
	wr.res.Agent.Reply = ""
	wr.v.reviewTree, wr.v.ended = nil, nil
	wr.v.commitNew = true // a prepared commit, not unchanged
	at := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	j := judgementOf(wr, at)
	record, sum, err := j.Seal()
	if err != nil {
		t.Fatal(err)
	}
	if rules.RecordSHA256(record) != sum {
		t.Fatal("hash")
	}
	back, err := rules.ParseJudgement(record)
	if err != nil {
		t.Fatal(err)
	}
	if !back.JudgedAt.Equal(at) {
		t.Errorf("judged_at %v", back.JudgedAt)
	}
	got := resultOf(back, wr.attemptID)
	if !reflect.DeepEqual(got, wr) {
		t.Errorf("round trip differs:\n got %+v\nwant %+v", got, wr)
	}
	// Unchanged: the commit is the parent and was not made.
	wr.v.commitNew = false
	if got := resultOf(judgementOf(wr, at), wr.attemptID); got.v.commitNew || !judgementOf(wr, at).Anchor.Unchanged {
		t.Error("unchanged lost")
	}
	// The reply is not kept.
	wr.res.Agent.Reply = "a long reply"
	if judgementOf(wr, at).Result.Agent.Reply != "" {
		t.Error("reply kept")
	}
}

func TestParseJudgementVersion(t *testing.T) {
	t.Parallel()
	if _, err := rules.ParseJudgement(`{"version":2}`); err == nil {
		t.Error("an unknown version was read")
	}
}
