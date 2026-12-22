package workflow

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/glob"
	"github.com/gogol-ai/gogol/internal/jsonschema"
)

// Limits of declared outputs.
const (
	// MaxSchemaBytes bounds a result schema file.
	MaxSchemaBytes = 64 << 10
	// MaxResultBytes bounds a task's result JSON.
	MaxResultBytes = 64 << 10
	// MaxOutputFileBytes bounds one captured output file.
	MaxOutputFileBytes = 16 << 20
	// MaxOutputNameLen bounds an output or input name.
	MaxOutputNameLen = 48
	// MaxOutputsPerTask bounds the files a task declares, and its inputs.
	MaxOutputsPerTask = 32
)

var outputNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// ValidOutputName reports whether s is a usable output or input name:
// lowercase letters, digits and underscores, starting with a letter.
func ValidOutputName(s string) bool {
	return len(s) <= MaxOutputNameLen && outputNamePattern.MatchString(s)
}

// InputRef is a parsed input reference.
type InputRef struct {
	Name     string // the consumer's name for it
	Task     string // the producing task
	Result   bool   // the producer's result, else one of its files
	FileName string // the producer's output name when !Result
}

// String is the reference as written in a workflow.
func (r InputRef) String() string {
	if r.Result {
		return r.Task + ".result"
	}
	return r.Task + ".files." + r.FileName
}

// refCandidates lists the readings of a reference. Task ids may contain
// dots, so "a.files.result" is the file "result" of task "a" or the result
// of a task named "a.files"; ParseInputs picks the one whose task exists.
func refCandidates(name, ref string) []InputRef {
	var out []InputRef
	if i := strings.LastIndex(ref, ".files."); i > 0 && ValidOutputName(ref[i+len(".files."):]) {
		out = append(out, InputRef{Name: name, Task: ref[:i], FileName: ref[i+len(".files."):]})
	}
	if strings.HasSuffix(ref, ".result") && len(ref) > len(".result") {
		out = append(out, InputRef{Name: name, Task: strings.TrimSuffix(ref, ".result"), Result: true})
	}
	return out
}

// ParseInputs resolves the task's input references against the workflow's
// tasks, sorted by input name.
func (w *Workflow) ParseInputs(t Task) ([]InputRef, error) {
	names := make([]string, 0, len(t.Inputs))
	for n := range t.Inputs {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []InputRef
	for _, n := range names {
		r, err := w.parseRef(n, t.Inputs[n])
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (w *Workflow) parseRef(name, ref string) (InputRef, error) {
	var found []InputRef
	for _, c := range refCandidates(name, ref) {
		if _, ok := w.Task(c.Task); ok {
			found = append(found, c)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		if c := refCandidates(name, ref); len(c) > 0 {
			return InputRef{}, fmt.Errorf("input %q: reference %q names unknown task %q", name, ref, c[0].Task)
		}
		return InputRef{}, fmt.Errorf("input %q: reference %q must be <task>.files.<name> or <task>.result", name, ref)
	}
	return InputRef{}, fmt.Errorf("input %q: reference %q is ambiguous (it reads as %s and as %s); rename a task", name, ref, found[0], found[1])
}

// dependsOnTransitively returns every task id id depends on, directly or
// through others.
func (w *Workflow) ancestors(id string) map[string]bool {
	out := map[string]bool{}
	var walk func(string)
	walk = func(id string) {
		t, ok := w.Task(id)
		if !ok {
			return
		}
		for _, d := range t.DependsOn {
			if !out[d] {
				out[d] = true
				walk(d)
			}
		}
	}
	walk(id)
	return out
}

// mustSucceedBefore reports whether producer is guaranteed to have
// succeeded when task consumer starts: some dependency path from
// consumer to producer passes only through tasks with trigger rule
// all_success, consumer included and producer excluded. An all_success task
// starts only after each dependency succeeded, so by induction along such a
// path the producer succeeded. Otherwise via names an all_done task on a
// path to producer (consumer itself, if it is one).
func (w *Workflow) mustSucceedBefore(consumer, producer string) (ok bool, via string) {
	c, found := w.Task(consumer)
	if !found {
		return false, ""
	}
	if c.Rule() == TriggerAllDone {
		return false, consumer
	}
	seen := map[string]bool{}
	var reach func(t Task) bool
	reach = func(t Task) bool {
		for _, d := range t.DependsOn {
			if d == producer {
				return true
			}
			if seen[d] {
				continue
			}
			seen[d] = true
			dt, found := w.Task(d)
			if !found {
				continue
			}
			if dt.Rule() == TriggerAllDone {
				if via == "" && w.ancestors(d)[producer] {
					via = d
				}
				continue
			}
			if reach(dt) {
				return true
			}
		}
		return false
	}
	if reach(c) {
		return true, ""
	}
	return false, via
}

// validateOutputs checks the declared outputs and inputs of every task.
func validateOutputs(w *Workflow) []string {
	var p []string
	add := func(format string, args ...any) { p = append(p, fmt.Sprintf(format, args...)) }
	for i, t := range w.Tasks {
		label := TaskLabel(i, t.ID)
		if len(t.OutputFiles) > MaxOutputsPerTask {
			add("%s: %d output files declared, at most %d allowed", label, len(t.OutputFiles), MaxOutputsPerTask)
		}
		if len(t.Inputs) > MaxOutputsPerTask {
			add("%s: %d inputs declared, at most %d allowed", label, len(t.Inputs), MaxOutputsPerTask)
		}
		for _, name := range sortedKeys(t.OutputFiles) {
			path := t.OutputFiles[name]
			if !ValidOutputName(name) {
				add("%s: invalid output name %q (allowed: lowercase letters, digits and underscores, starting with a letter, at most %d characters)", label, name, MaxOutputNameLen)
			}
			if msg := checkOutputPath(path); msg != "" {
				add("%s: output %q: path %q %s", label, name, path, msg)
			} else if len(t.Writes) > 0 && !glob.MatchAny(t.Writes, path) {
				add("%s: output %q: path %q does not match the task's writes, so the task could not write it", label, name, path)
			}
		}
		if t.HasResult() {
			if strings.ContainsRune(t.ResultSchemaFile, 0) {
				add("%s: outputs.result.schema must not contain a NUL byte", label)
			}
			if t.Caps().Verdict && t.Verdict != VerdictRequired {
				add("%s: outputs.result needs verdict: required on an agent task: the result travels in the verdict line", label)
			}
			if t.ResultSchema != "" {
				if _, err := jsonschema.Compile([]byte(t.ResultSchema)); err != nil {
					where := "result schema"
					if t.ResultSchemaFile == "" {
						where = "outputs.result.schema (inline)"
					}
					add("%s: %s: %v", label, where, err)
				}
			}
		}
		if len(t.Inputs) == 0 {
			continue
		}
		anc := w.ancestors(t.ID)
		upper := map[string]string{}
		for _, name := range sortedKeys(t.Inputs) {
			ref := t.Inputs[name]
			if !ValidOutputName(name) {
				add("%s: invalid input name %q (allowed: lowercase letters, digits and underscores, starting with a letter, at most %d characters)", label, name, MaxOutputNameLen)
			}
			if prev, dup := upper[strings.ToUpper(name)]; dup {
				add("%s: inputs %q and %q share the variable %s%s", label, prev, name, executor.EnvInputPrefix, strings.ToUpper(name))
			}
			upper[strings.ToUpper(name)] = name
			r, err := w.parseRef(name, ref)
			if err != nil {
				add("%s: %v", label, err)
				continue
			}
			prod, _ := w.Task(r.Task)
			switch {
			case r.Task == t.ID:
				add("%s: input %q refers to the task itself", label, name)
			case !anc[r.Task]:
				add("%s: input %q refers to %q, which is not among its dependencies (directly or transitively)", label, name, ref)
			case r.Result && !prod.HasResult():
				add("%s: input %q refers to %q, but task %q declares no result", label, name, ref, r.Task)
			case !r.Result && prod.OutputFiles[r.FileName] == "":
				add("%s: input %q refers to %q, but task %q declares no output file %q", label, name, ref, r.Task, r.FileName)
			default:
				if ok, via := w.mustSucceedBefore(t.ID, r.Task); !ok {
					who := fmt.Sprintf("task %q", via)
					if via == t.ID {
						who = "the task itself"
					}
					add("%s: input %q refers to %q, but %s has trigger_rule %s and may start after %q failed; an input needs a dependency path to its producer through trigger_rule %s tasks only", label, name, ref, who, TriggerAllDone, r.Task, TriggerAllSuccess)
				}
			}
		}
	}
	return p
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// checkOutputPath returns why p is not a usable output path, or "": a
// literal path inside the working directory, with no glob characters.
func checkOutputPath(p string) string {
	if err := glob.Validate(p); err != nil {
		return "is not usable: " + err.Error()
	}
	if strings.ContainsAny(p, "*?[") {
		return "must be one file, without glob characters"
	}
	return ""
}
