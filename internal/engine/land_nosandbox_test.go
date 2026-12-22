//go:build unix

package engine_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// --no-sandbox for the gate with the fake gate: the flag
// reaches Prepare, and the landing records how the gate's checks ran.

func unsandboxed(r land.GateResult) land.GateResult {
	r.Sandbox, r.SandboxDisabled = "none", true
	return r
}

func TestLandNoSandboxRecorded(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, guardedWF)
	g.result = unsandboxed(gatePassed())
	res, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g, NoSandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.requests) != 1 || !g.requests[0].NoSandbox || res.Overridden || res.Gate == nil || !res.Gate.SandboxDisabled {
		t.Fatalf("requests %+v result %+v", g.requests, res)
	}
	p := e.landedPayload(t, w.id)
	gate, _ := p["gate"].(map[string]any)
	if gate["sandbox"] != "none" || gate["sandbox_disabled"] != true || gate["overridden"] != false || p["accepted_unverified"] != false {
		t.Errorf("event %v", p)
	}
	l, err := runmodel.ParseLanded(e.lastEventRecord(t, w.id, runmodel.EventLanded))
	if err != nil || l.Gate == nil || !l.Gate.SandboxDisabled || l.Gate.Sandbox != "none" {
		t.Errorf("parsed %+v %v", l.Gate, err)
	}
}

func TestLandWithoutNoSandbox(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, guardedWF)
	g.result.Sandbox = "seatbelt"
	if _, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeMerge, Gate: g}); err != nil {
		t.Fatal(err)
	}
	if len(g.requests) != 1 || g.requests[0].NoSandbox {
		t.Errorf("requests %+v", g.requests)
	}
	gate, _ := e.landedPayload(t, w.id)["gate"].(map[string]any)
	if _, ok := gate["sandbox_disabled"]; ok || gate["sandbox"] != "seatbelt" {
		t.Errorf("gate %v", gate)
	}
}

func TestLandNoSandboxWithOverride(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, guardedWF)
	g.result = unsandboxed(failedGate(true))
	res, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeMerge, Gate: g, NoSandbox: true,
		AcceptUnverified: true, Reason: "main is red"})
	if err != nil || !res.Overridden {
		t.Fatalf("%+v %v", res, err)
	}
	p := e.landedPayload(t, w.id)
	gate, _ := p["gate"].(map[string]any)
	if gate["overridden"] != true || gate["sandbox_disabled"] != true || p["accepted_unverified"] != true || p["reason"] != "main is red" {
		t.Errorf("event %v", p)
	}
}

// A recovered landing copies how the gate it cites ran.
func TestLandRecoveredCitesUnsandboxedGate(t *testing.T) {
	e := newEnv(t)
	w, g := e.gatedRun(t, guardedWF)
	g.result = unsandboxed(gatePassed())
	g.onRun = func() {
		detail := map[string]any{"result": runmodel.VerifyVerified, "target": g.candidates[len(g.candidates)-1], "target_source": "candidate",
			"counts": map[string]int{"reproduced": 1}, "candidate_counts": map[string]int{"reproduced": 1},
			"sandbox": "none", "sandbox_disabled": true}
		if err := e.store.AppendRunEvent(context.Background(), w.id, runmodel.EventVerified, detail, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	req := land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g, NoSandbox: true}
	crashAt(t, "before-record", func() { e.landReq(req) })
	res, err := e.landReq(req)
	if err != nil || !res.AlreadyContained || len(g.candidates) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	gate, _ := e.landedPayload(t, w.id)["gate"].(map[string]any)
	if gate["sandbox"] != "none" || gate["sandbox_disabled"] != true || !strings.HasPrefix(gate["result"].(string), "verified") {
		t.Errorf("gate %v", gate)
	}
}
