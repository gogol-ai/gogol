package runner

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/gogol-ai/gogol/internal/executor"
)

// Output says how to read a runner's reply from its standard output.
type Output struct {
	Format  string `yaml:"format" json:"format"`
	Text    *Field `yaml:"text,omitempty" json:"text,omitempty"`
	Session *Field `yaml:"session,omitempty" json:"session,omitempty"`
	Cost    *Field `yaml:"cost,omitempty" json:"cost,omitempty"`
	// CostScope says what a continued session's reported cost covers:
	// CostInvocation (the default) this run only, CostSession the whole
	// session so far, of which gogol then counts only the increase.
	CostScope string `yaml:"cost_scope,omitempty" json:"cost_scope,omitempty"`
	Error     *Field `yaml:"error,omitempty" json:"error,omitempty"`
	// Denials locates the actions the agent was refused for lack of
	// permission: a list, each entry reported as text.
	Denials *DenialsField `yaml:"denials,omitempty" json:"denials,omitempty"`
	// Classes map structured reply values to error classes. The first rule
	// whose value matches wins, and a match marks the reply as a failure.
	Classes []ClassRule `yaml:"classes,omitempty" json:"classes,omitempty"`
	// ResetAt locates when a rate limit resets; read only when the
	// reply's class is rate_limited, never from message text.
	ResetAt *ResetField `yaml:"reset_at,omitempty" json:"reset_at,omitempty"`
	// Usage locates the token counts of the reply. It never
	// affects the run budget; with execution.token_prices it may give an
	// estimated cost, kept apart from a reported one.
	Usage *UsageMapping `yaml:"usage,omitempty" json:"usage,omitempty"`
	// LiveUsage locates the token usage the program prints while it runs,
	// summed over its lines (live spend stop); nil when the runner
	// declares none, so its runs are never metered.
	LiveUsage *LiveUsageMapping `yaml:"live_usage,omitempty" json:"live_usage,omitempty"`
	// Completed, for jsonl, is the value that shows the program finished;
	// a reply without it fails as unknown.
	Completed *CompletedField `yaml:"completed,omitempty" json:"completed,omitempty"`
	// ForbiddenTools, for jsonl, are tool calls that stop the program as
	// soon as the stream shows one, failing the attempt as fatal.
	ForbiddenTools *ForbiddenToolsField `yaml:"forbidden_tools,omitempty" json:"forbidden_tools,omitempty"`
}

// LiveUsageMapping locates the token usage of a JSON-lines stream while the
// program runs: Where selects the lines that carry it, and every other
// field is a dotted path into such a line. Input and Output are required.
// Lines with the same ID are one message, counted once with the largest
// value of each count; without ID every line counts on its own. Model, when
// declared, names the model of a line's message. Input is the tokens not
// read from or written to a cache: an input that includes cached tokens can
// be revised down by a later line, so it is not accepted.
type LiveUsageMapping struct {
	Where      map[string]string `yaml:"where" json:"where"`
	ID         string            `yaml:"id,omitempty" json:"id,omitempty"`
	Model      string            `yaml:"model,omitempty" json:"model,omitempty"`
	Input      string            `yaml:"input" json:"input"`
	CacheRead  string            `yaml:"cache_read,omitempty" json:"cache_read,omitempty"`
	CacheWrite string            `yaml:"cache_write,omitempty" json:"cache_write,omitempty"`
	Output     string            `yaml:"output" json:"output"`
}

// liveKinds are the count keys of output.live_usage, in the order of
// LiveUsageMapping.paths.
var liveKinds = []string{"input", "cache_read", "cache_write", "output"}

// paths returns the count paths in the order of liveKinds; "" is a count
// the mapping does not declare.
func (u *LiveUsageMapping) paths() []string {
	return []string{u.Input, u.CacheRead, u.CacheWrite, u.Output}
}

// errLiveInclusive explains why live_usage has no input_includes_cache.
const errLiveInclusive = "output.live_usage: input_includes_cache is not accepted: live usage needs an input count that excludes cached tokens, since an input that includes them can be revised down by a later line and a stop could be taken on a figure that was never spent"

// UnmarshalYAML rejects unknown keys, with input_includes_cache explained,
// and values that are not plain paths.
func (u *LiveUsageMapping) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: output.live_usage must be a mapping", n.Line)
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "input_includes_cache" {
			return fmt.Errorf("line %d: %s", n.Content[i].Line, errLiveInclusive)
		}
	}
	if err := checkKeys(n, "output.live_usage", append([]string{"where", "id", "model"}, liveKinds...)...); err != nil {
		return err
	}
	type plain LiveUsageMapping
	return n.Decode((*plain)(u))
}

// UsageMapping locates each kind of token count in a reply, every field read
// like Output.Cost. Input and Output are required. InputIncludesCache says
// the reported input count already contains the cache read and cache write
// counts (codex), which gogol then subtracts: the recorded input is tokens
// neither read from nor written to a cache.
type UsageMapping struct {
	Input              *Field `yaml:"input,omitempty" json:"input,omitempty"`
	CacheRead          *Field `yaml:"cache_read,omitempty" json:"cache_read,omitempty"`
	CacheWrite         *Field `yaml:"cache_write,omitempty" json:"cache_write,omitempty"`
	Output             *Field `yaml:"output,omitempty" json:"output,omitempty"`
	Reasoning          *Field `yaml:"reasoning,omitempty" json:"reasoning,omitempty"`
	InputIncludesCache bool   `yaml:"input_includes_cache,omitempty" json:"input_includes_cache,omitempty"`
}

// usageKinds are the keys of output.usage that locate a count, in the order
// the stream reader keeps them.
var usageKinds = []string{"input", "cache_read", "cache_write", "output", "reasoning"}

// fields returns the count fields in the order of usageKinds.
func (u *UsageMapping) fields() []*Field {
	return []*Field{u.Input, u.CacheRead, u.CacheWrite, u.Output, u.Reasoning}
}

// UnmarshalYAML rejects unknown keys: a misspelled kind would silently read
// as unknown.
func (u *UsageMapping) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: output.usage must be a mapping", n.Line)
	}
	if err := checkKeys(n, "output.usage", append(append([]string{}, usageKinds...), "input_includes_cache")...); err != nil {
		return err
	}
	type plain UsageMapping
	return n.Decode((*plain)(u))
}

// Formats of Output.ResetAt: seconds since the Unix epoch, milliseconds
// since it, an RFC 3339 string, or seconds from the end of the attempt.
const (
	ResetUnix    = "unix"
	ResetUnixMS  = "unix_ms"
	ResetRFC3339 = "rfc3339"
	ResetSeconds = "seconds"
)

// ResetField locates the reset time of a rate limit in a reply: a dotted
// path, for JSON lines an optional where condition, and the value's format.
type ResetField struct {
	Path   string            `yaml:"path" json:"path"`
	Where  map[string]string `yaml:"where,omitempty" json:"where,omitempty"`
	Format string            `yaml:"format" json:"format"`
}

// UnmarshalYAML rejects unknown keys and null where values, as for Field.
func (f *ResetField) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: output.reset_at must be a {path, where, format} mapping", n.Line)
	}
	if err := checkKeys(n, "output.reset_at", "path", "where", "format"); err != nil {
		return err
	}
	type plain ResetField
	return n.Decode((*plain)(f))
}

// Values of Output.CostScope.
const (
	CostInvocation = "invocation"
	CostSession    = "session"
)

// ClassRule assigns an error class when the value at Path (in the last
// line matching Where, for JSON lines) equals Equals. Values are compared
// as text: strings as they are, true, false and null as those words; numbers
// compare by value (equals: 1.0 matches 1).
//
// A rule with ExitCode reads nothing from the reply: it assigns its class
// when the program exited by itself with that code, MinExitCode to
// MaxExitCode, and sets none of Path, Where and Equals.
type ClassRule struct {
	Path     string            `yaml:"path,omitempty" json:"path,omitempty"`
	Where    map[string]string `yaml:"where,omitempty" json:"where,omitempty"`
	Equals   string            `yaml:"equals,omitempty" json:"equals,omitempty"`
	ExitCode int               `yaml:"exit_code,omitempty" json:"exit_code,omitempty"`
	Class    string            `yaml:"class" json:"class"`
}

// The exit codes a class rule may name: 0 is a program that succeeded,
// which no rule may fail, and a process exits with at most 255.
const (
	MinExitCode = 1
	MaxExitCode = 255
)

// onExit reports whether the rule reads the exit code, not the reply.
func (r ClassRule) onExit() bool { return r.ExitCode != 0 }

// UnmarshalYAML requires equals to be a scalar that is present: YAML null
// (or a missing key) would decode as "" and match an empty string, never
// JSON null. To match null, write equals: "null". Unknown keys are errors:
// a misspelled where would make the rule match every line.
func (r *ClassRule) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: classes: each rule must be a mapping", n.Line)
	}
	if err := checkKeys(n, "classes rule", "path", "where", "equals", "exit_code", "class"); err != nil {
		return err
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value != "exit_code" {
			continue
		}
		// Checked here, where 0 can still be told from a rule without the
		// key: decoded, both are the zero value.
		v := n.Content[i+1]
		var code int
		if v.Kind != yaml.ScalarNode || v.Tag != "!!int" || v.Decode(&code) != nil || code < MinExitCode || code > MaxExitCode {
			return fmt.Errorf("line %d: classes: exit_code must be a whole number from %d to %d", v.Line, MinExitCode, MaxExitCode)
		}
		for j := 0; j+1 < len(n.Content); j += 2 {
			switch k := n.Content[j].Value; k {
			case "path", "where", "equals":
				return fmt.Errorf("line %d: classes: a rule is either exit_code or path with equals, not both (%s is set)", n.Content[j].Line, k)
			}
		}
		type plain ClassRule
		return n.Decode((*plain)(r))
	}
	type plain ClassRule
	if err := n.Decode((*plain)(r)); err != nil {
		return err
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value != "equals" {
			continue
		}
		v := n.Content[i+1]
		if v.Kind != yaml.ScalarNode || v.Tag == "!!null" {
			return fmt.Errorf("line %d: classes: equals must be a string, number or boolean (quote \"null\" to match JSON null)", v.Line)
		}
		return nil
	}
	return fmt.Errorf("line %d: classes: equals is required", n.Line)
}

// checkKeys rejects keys of mapping n other than allowed, also in mappings
// merged into it ("<<: *anchor"), and null values of its where mapping,
// which would decode as "" and never match JSON null.
func checkKeys(n *yaml.Node, what string, allowed ...string) error {
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		switch {
		case k.Value == "<<":
			merged := []*yaml.Node{v}
			if v.Kind == yaml.SequenceNode {
				merged = v.Content
			}
			for _, m := range merged {
				for m.Kind == yaml.AliasNode {
					m = m.Alias
				}
				if m.Kind != yaml.MappingNode {
					return fmt.Errorf("line %d: %s: only mappings can be merged", m.Line, what)
				}
				if err := checkKeys(m, what, allowed...); err != nil {
					return err
				}
			}
		case !contains(allowed, k.Value):
			return fmt.Errorf("line %d: field %q not found in %s", k.Line, k.Value, what)
		case k.Value == "where" || k.Value == "restart":
			if err := checkWhere(v, what); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkWhere rejects null values in a where mapping, also in mappings
// merged into it.
func checkWhere(v *yaml.Node, what string) error {
	for v.Kind == yaml.AliasNode {
		v = v.Alias
	}
	for j := 0; j+1 < len(v.Content) && v.Kind == yaml.MappingNode; j += 2 {
		k, w := v.Content[j], v.Content[j+1]
		if k.Value == "<<" {
			merged := []*yaml.Node{w}
			if w.Kind == yaml.SequenceNode {
				merged = w.Content
			}
			for _, m := range merged {
				if err := checkWhere(m, what); err != nil {
					return err
				}
			}
			continue
		}
		for w.Kind == yaml.AliasNode {
			w = w.Alias
		}
		if w.Kind == yaml.ScalarNode && w.Tag == "!!null" {
			return fmt.Errorf("line %d: %s: where value must not be null (quote \"null\" to match JSON null)", w.Line, what)
		}
	}
	return nil
}

// Field locates one value in a JSON reply: a dotted path into an object,
// and for JSON lines an optional equality condition on fields, each given
// by a dotted path.
//
// Join (output.text of a jsonl runner only) concatenates the string values
// of every matching line in stream order, instead of keeping the last;
// Restart, an equality condition of the same form, empties the
// concatenation at each line it matches (a program that streams its reply
// in chunks, turn after turn).
type Field struct {
	Path    string            `json:"path"`
	Where   map[string]string `json:"where,omitempty"`
	Join    bool              `json:"join,omitempty"`
	Restart map[string]string `json:"restart,omitempty"`
}

// CompletedField says how a jsonl reply shows that the program finished:
// the last line matching Where must hold Equals at Path. Without it the
// attempt fails, whatever its exit status and reply text.
type CompletedField struct {
	Path   string            `yaml:"path" json:"path"`
	Where  map[string]string `yaml:"where,omitempty" json:"where,omitempty"`
	Equals string            `yaml:"equals" json:"equals"`
}

// UnmarshalYAML rejects unknown keys and null where values.
func (c *CompletedField) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: output.completed must be a mapping", n.Line)
	}
	if err := checkKeys(n, "output.completed", "path", "where", "equals"); err != nil {
		return err
	}
	type plain CompletedField
	return n.Decode((*plain)(c))
}

// ForbiddenToolsField names tools a jsonl reply must never show being
// called: a line matching Where whose value at Path is one of Names is a
// call of one. Without ID and Result the call itself stops the program at
// once and the attempt fails with class fatal. With them, the call's id
// (at ID in the call's line) is kept, and only a line matching Result
// with that id (at Result.ID) stops it: a call that the program refused
// or that named a tool it does not offer never ran, and costs nothing.
type ForbiddenToolsField struct {
	Path   string               `yaml:"path" json:"path"`
	Where  map[string]string    `yaml:"where,omitempty" json:"where,omitempty"`
	Names  []string             `yaml:"names" json:"names"`
	ID     string               `yaml:"id,omitempty" json:"id,omitempty"`
	Result *ForbiddenToolResult `yaml:"result,omitempty" json:"result,omitempty"`
}

// ForbiddenToolResult locates the line that shows a forbidden call
// succeeded: one matching Where whose value at ID is the call's id.
type ForbiddenToolResult struct {
	Where map[string]string `yaml:"where" json:"where"`
	ID    string            `yaml:"id" json:"id"`
}

// UnmarshalYAML rejects unknown keys and null where values.
func (r *ForbiddenToolResult) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: output.forbidden_tools.result must be a mapping", n.Line)
	}
	if err := checkKeys(n, "output.forbidden_tools.result", "where", "id"); err != nil {
		return err
	}
	type plain ForbiddenToolResult
	return n.Decode((*plain)(r))
}

// UnmarshalYAML rejects unknown keys and null where values.
func (f *ForbiddenToolsField) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: output.forbidden_tools must be a mapping", n.Line)
	}
	if err := checkKeys(n, "output.forbidden_tools", "path", "where", "names", "id", "result"); err != nil {
		return err
	}
	type plain ForbiddenToolsField
	return n.Decode((*plain)(f))
}

// DenialsField locates a list of refused actions. An entry that is a string
// is reported as it is; for an object, Name is the path of its tool name and
// Detail the paths tried in order for what it was asked to do (a command, a
// file), e.g. "Bash: touch x". With Fail, a reply with a refused action
// fails the attempt as fatal: for a program whose refusal ends its turn.
type DenialsField struct {
	Path   string            `yaml:"path" json:"path"`
	Where  map[string]string `yaml:"where,omitempty" json:"where,omitempty"`
	Name   string            `yaml:"name,omitempty" json:"name,omitempty"`
	Detail []string          `yaml:"detail,omitempty" json:"detail,omitempty"`
	Fail   bool              `yaml:"fail,omitempty" json:"fail,omitempty"`
}

// UnmarshalYAML rejects unknown keys and null where values, as for Field.
func (d *DenialsField) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: output.denials must be a mapping", n.Line)
	}
	if err := checkKeys(n, "output.denials", "path", "where", "name", "detail", "fail"); err != nil {
		return err
	}
	type plain DenialsField
	return n.Decode((*plain)(d))
}

// UnmarshalYAML accepts either a bare path string or {path, where}.
func (f *Field) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		f.Path = n.Value
		return nil
	}
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: field must be a path or a {path, where} mapping", n.Line)
	}
	if err := checkKeys(n, "output field", "path", "where", "join", "restart"); err != nil {
		return err
	}
	var raw struct {
		Path    string            `yaml:"path"`
		Where   map[string]string `yaml:"where"`
		Join    bool              `yaml:"join"`
		Restart map[string]string `yaml:"restart"`
	}
	if err := n.Decode(&raw); err != nil {
		return err
	}
	f.Path, f.Where, f.Join, f.Restart = raw.Path, raw.Where, raw.Join, raw.Restart
	return nil
}

func validPath(path string) bool {
	return path != "" && !strings.HasPrefix(path, ".") && !strings.HasSuffix(path, ".") && !strings.Contains(path, "..")
}

// classNames lists the classes a rule may name: every class except those
// gogol sets itself.
func classNames() string {
	var names []string
	for _, c := range executor.ErrorClasses {
		if !c.GogolOnly() {
			names = append(names, string(c))
		}
	}
	return strings.Join(names, ", ")
}

// liveUsageProblems validates output.live_usage: format jsonl, a where, the
// input and output paths, and valid paths everywhere.
func liveUsageProblems(format string, u *LiveUsageMapping) []string {
	var p []string
	if format != FormatJSONL {
		p = append(p, fmt.Sprintf("output.live_usage: live usage needs format %s (lines read while the program runs), got %q", FormatJSONL, format))
	}
	if len(u.Where) == 0 {
		p = append(p, "output.live_usage.where is required: it selects the lines that carry usage while the program runs")
	}
	for _, wk := range sortedKeys(u.Where) {
		if !validPath(wk) {
			p = append(p, fmt.Sprintf("output.live_usage: invalid where path %q", wk))
		}
	}
	if u.Input == "" {
		p = append(p, "output.live_usage.input is required")
	}
	if u.Output == "" {
		p = append(p, "output.live_usage.output is required")
	}
	named := map[string]string{"id": u.ID, "model": u.Model}
	for i, k := range liveKinds {
		named[k] = u.paths()[i]
	}
	for _, k := range sortedKeys(named) {
		if v := named[k]; v != "" && !validPath(v) {
			p = append(p, fmt.Sprintf("output.live_usage.%s: invalid path %q", k, v))
		}
	}
	return p
}
