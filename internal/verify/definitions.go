package verify

import (
	"slices"
	"strings"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// Projection is what verify compares of a task's definition:
// what a check proves depends on these, not on runners, prompts, budgets
// or the flags a run was started with.
type Projection struct {
	Checks    []workflow.Check
	Protected []string // sorted
	Writes    []string // sorted
	Env       []string // nil: no allowlist; empty: start clean
	Reviewed  bool
	// AssumptionApproval: the task is under assumption approval,
	// the effective value.
	AssumptionApproval bool
	// DoneIf is the task's completion probe, nil when it
	// declares none: what an adoption of the task rests on.
	DoneIf *workflow.Check
	// Isolation is the task's isolation, "" for none.
	Isolation string
}

// Project is the projection of t.
func Project(t workflow.Task) Projection {
	p := Projection{Checks: t.Checks, Protected: sorted(t.ProtectedFiles), Writes: sorted(t.Writes), Reviewed: t.Review != nil,
		AssumptionApproval: t.UnderAssumptionApproval(), DoneIf: t.DoneIf, Isolation: t.Isolation}
	if t.Env != nil {
		p.Env = sorted(t.Env)
		if p.Env == nil {
			p.Env = []string{}
		}
	}
	return p
}

func sorted(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	out := slices.Clone(s)
	slices.Sort(out)
	return out
}

// CompareDefinitions reports, as mismatches, every difference between the
// trusted workflow and the run's snapshot: the set of tasks, and per task
// its checks (name, command, timeout, in order), protected_files, writes,
// env, whether it is reviewed, whether it is under assumption approval and
// its done_if probe (presence, command, timeout), its isolation and each
// check's lane_only. only, if set, restricts
// the per-task comparison to one task.
func CompareDefinitions(trusted, snap *workflow.Workflow, only string) []Item {
	var out []Item
	def := func(task, field, recorded, now string) {
		out = append(out, Item{Task: task, What: "definition " + field, Recorded: recorded, Now: now, Kind: KindMismatch,
			Detail: "the snapshot differs from the trusted workflow", Contrib: Mismatch, Count: CountDefinition})
	}
	ids := func(w *workflow.Workflow) []string {
		var out []string
		for _, t := range w.Tasks {
			out = append(out, t.ID)
		}
		return out
	}
	// The setup prepares what every recorded check ran on: it is
	// compared whatever task is asked for.
	if !trusted.Setup.Same(snap.Setup) {
		def("", "execution.setup", setupText(snap.Setup, trusted.Setup), setupText(trusted.Setup, snap.Setup))
	}
	for _, id := range ids(trusted) {
		if _, ok := snap.Task(id); !ok && (only == "" || only == id) {
			def(id, "task", "absent", "defined")
		}
	}
	for _, id := range ids(snap) {
		if _, ok := trusted.Task(id); !ok && (only == "" || only == id) {
			def(id, "task", "defined", "absent")
		}
	}
	for _, tt := range trusted.Tasks {
		if only != "" && tt.ID != only {
			continue
		}
		st, ok := snap.Task(tt.ID)
		if !ok {
			continue
		}
		a, b := Project(tt), Project(st)
		recByName := map[string]workflow.Check{}
		for _, c := range b.Checks {
			recByName[c.Name] = c
		}
		trustByName := map[string]bool{}
		for _, c := range a.Checks {
			trustByName[c.Name] = true
			r, ok := recByName[c.Name]
			switch {
			case !ok:
				def(tt.ID, "check "+c.Name, "absent", c.Command)
			case r.Command != c.Command:
				def(tt.ID, "check "+c.Name, r.Command, c.Command)
			case r.Timeout != c.Timeout:
				def(tt.ID, "check "+c.Name+" timeout", r.Timeout.String(), c.Timeout.String())
			case r.LaneOnly != c.LaneOnly:
				def(tt.ID, "check "+c.Name+" lane_only", yes(r.LaneOnly), yes(c.LaneOnly))
			}
		}
		// The order of the checks both define.
		var ta, tb []string
		for _, c := range a.Checks {
			if _, ok := recByName[c.Name]; ok {
				ta = append(ta, c.Name)
			}
		}
		for _, c := range b.Checks {
			if trustByName[c.Name] {
				tb = append(tb, c.Name)
			}
		}
		if !slices.Equal(ta, tb) {
			def(tt.ID, "check order", list(tb), list(ta))
		}
		for _, c := range b.Checks {
			if !trustByName[c.Name] {
				def(tt.ID, "check "+c.Name, c.Command, "absent")
			}
		}
		if !slices.Equal(a.Protected, b.Protected) {
			def(tt.ID, "protected_files", list(b.Protected), list(a.Protected))
		}
		if !slices.Equal(a.Writes, b.Writes) {
			def(tt.ID, "writes", list(b.Writes), list(a.Writes))
		}
		if (a.Env == nil) != (b.Env == nil) || !slices.Equal(a.Env, b.Env) {
			def(tt.ID, "env", envText(b.Env), envText(a.Env))
		}
		if a.Reviewed != b.Reviewed {
			def(tt.ID, "review", yes(b.Reviewed), yes(a.Reviewed))
		}
		if a.Isolation != b.Isolation {
			def(tt.ID, "isolation", isolationText(b.Isolation), isolationText(a.Isolation))
		}
		if a.AssumptionApproval != b.AssumptionApproval {
			def(tt.ID, "assumption_approval", approvalText(b.AssumptionApproval), approvalText(a.AssumptionApproval))
		}
		// The probe, as a check: whether there is one, its command and
		// its timeout.
		switch {
		case a.DoneIf == nil && b.DoneIf == nil:
		case b.DoneIf == nil:
			def(tt.ID, "done_if", "absent", a.DoneIf.Command)
		case a.DoneIf == nil:
			def(tt.ID, "done_if", b.DoneIf.Command, "absent")
		case a.DoneIf.Command != b.DoneIf.Command:
			def(tt.ID, "done_if", b.DoneIf.Command, a.DoneIf.Command)
		case a.DoneIf.Timeout != b.DoneIf.Timeout:
			def(tt.ID, "done_if timeout", b.DoneIf.Timeout.String(), a.DoneIf.Timeout.String())
		}
	}
	return out
}

func isolationText(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func list(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ",")
}

func envText(s []string) string {
	if s == nil {
		return "inherit"
	}
	if len(s) == 0 {
		return "[]"
	}
	return strings.Join(s, ",")
}

func approvalText(on bool) string {
	if on {
		return workflow.AssumptionTask
	}
	return workflow.AssumptionOff
}

func yes(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// setupText describes setup s for a definition mismatch against other: its
// command, and what else differs when the commands are the same.
func setupText(s, other *workflow.Setup) string {
	if s == nil {
		return "none"
	}
	if other == nil || s.Command != other.Command {
		return s.Command
	}
	text := s.Command + " (timeout " + s.Timeout.String()
	if s.Env != nil {
		text += ", env [" + strings.Join(s.Env, " ") + "]"
	}
	return text + ")"
}
