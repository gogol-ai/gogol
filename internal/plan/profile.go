package plan

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"

	"gopkg.in/yaml.v3"
)

// TickedCheck is the name of the check every generated agent task gets.
const TickedCheck = "tasks-ticked"

// ScopeCheck is the name of the check every group task of a plan with
// lanes gets.
const ScopeCheck = "tasks-scope"

// ownedTaskKeys are the task fields the plan decides: a profile may not set
// them.
// trigger_rule and always_run are among them: a group must not start after
// a group it depends on failed.
// isolation is decided by lanes.
var ownedTaskKeys = []string{"id", "executor", "depends_on", "prompt", "followup_prompt", "command", "inputs", "outputs", "trigger_rule", "always_run", "isolation"}

var groupIDRE = regexp.MustCompile(`^group-[0-9]+$`)

// Profile states what a specification does not: how the generated tasks
// run. Task and Execution are kept as YAML and copied into the workflow
// uninterpreted, so the workflow format stays defined in one place.
type Profile struct {
	Path         string
	Data         []byte
	Execution    *yaml.Node // a mapping, or nil
	Task         *yaml.Node // a mapping, or nil
	groupChecks  []groupCheckSet
	Instructions string       // added to every prompt
	Final        []*yaml.Node // shell tasks appended after the last group
	// Lanes makes every group task a lane; GroupWrites is the
	// write area of a group, by number, which replaces task.writes.
	Lanes       bool
	GroupWrites map[int][]string
	// InferDependencies lets a group without a "Depends on:" line wait
	// only for the groups whose areas meet its own. It is a
	// policy of the plan, apart from lanes, and needs them for the areas.
	InferDependencies bool
}

type groupCheckSet struct {
	number int
	checks []*yaml.Node
}

// ReadProfile reads and checks the profile file at path.
func ReadProfile(path string) (*Profile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseProfile(path, data)
}

// ParseProfile checks a profile's text. Every error names path and the key.
func ParseProfile(path string, data []byte) (*Profile, error) {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("profile %s: %s", path, fmt.Sprintf(format, a...))
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, bad("the file is empty")
		}
		return nil, bad("%v", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, bad("the file holds more than one YAML document")
	}
	root := &doc
	if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		return nil, bad("expected a mapping with version, execution, task, group_checks, instructions, final, lanes, group_writes and infer_dependencies")
	}
	if line := sharedNode(root); line > 0 {
		return nil, bad("line %d: YAML anchors, aliases and merge keys are not supported in a profile; write the value out", line)
	}
	p := &Profile{Path: path, Data: data}
	version := ""
	seen := map[string]bool{}
	for i := 0; i+1 < len(root.Content); i += 2 {
		key, val := root.Content[i].Value, root.Content[i+1]
		if seen[key] {
			return nil, bad("key %q is given twice", key)
		}
		seen[key] = true
		switch key {
		case "version":
			version = val.Value
		case "execution":
			if val.Kind != yaml.MappingNode {
				return nil, bad("execution: expected a mapping")
			}
			p.Execution = val
		case "task":
			if val.Kind != yaml.MappingNode {
				return nil, bad("task: expected a mapping of agent task fields")
			}
			p.Task = val
		case "group_checks":
			sets, err := parseGroupChecks(val)
			if err != nil {
				return nil, bad("%v", err)
			}
			p.groupChecks = sets
		case "instructions":
			if val.Kind != yaml.ScalarNode {
				return nil, bad("instructions: expected text")
			}
			p.Instructions = val.Value
		case "final":
			if val.Kind != yaml.SequenceNode {
				return nil, bad("final: expected a list of shell tasks")
			}
			p.Final = val.Content
		case "lanes":
			if val.Kind != yaml.ScalarNode || val.Tag != "!!bool" {
				return nil, bad("lanes: expected true or false, got %q", val.Value)
			}
			p.Lanes = val.Value == "true"
		case "group_writes":
			gw, err := parseGroupWrites(val)
			if err != nil {
				return nil, bad("%v", err)
			}
			p.GroupWrites = gw
		case "infer_dependencies":
			if val.Kind != yaml.ScalarNode || val.Tag != "!!bool" {
				return nil, bad("infer_dependencies: expected true or false, got %q", val.Value)
			}
			p.InferDependencies = val.Value == "true"
		default:
			return nil, bad("unknown key %q (known: version, execution, task, group_checks, instructions, final, lanes, group_writes, infer_dependencies)", key)
		}
	}
	if version != "v1" {
		return nil, bad("version: expected v1, got %q", version)
	}
	if p.Task != nil {
		for _, k := range ownedTaskKeys {
			if mapValue(p.Task, k) != nil {
				return nil, bad("task.%s: the plan sets this field itself; remove it", k)
			}
		}
		if checks := mapValue(p.Task, "checks"); checks != nil && checks.Kind == yaml.SequenceNode {
			for _, c := range checks.Content {
				if n := mapValue(c, "name"); n != nil && n.Value == TickedCheck {
					return nil, bad("task.checks: the name %q is the plan's own check; choose another", TickedCheck)
				}
			}
		}
	}
	if err := p.checkLanes(); err != nil {
		return nil, bad("%v", err)
	}
	for i, f := range p.Final {
		if f.Kind != yaml.MappingNode {
			return nil, bad("final[%d]: expected a shell task (a mapping with id and command)", i)
		}
		id := mapValue(f, "id")
		if id == nil || id.Kind != yaml.ScalarNode || id.Value == "" {
			return nil, bad("final[%d]: id is required", i)
		}
		if groupIDRE.MatchString(id.Value) {
			return nil, bad("final[%d]: id %q is the name of a generated task; choose another", i, id.Value)
		}
		if c := mapValue(f, "command"); c == nil || c.Kind != yaml.ScalarNode || c.Value == "" {
			return nil, bad("final[%d] (%s): command is required: a final task is a shell task", i, id.Value)
		}
		if e := mapValue(f, "executor"); e != nil && e.Value != "shell" {
			return nil, bad("final[%d] (%s): executor %q: a final task is a shell task", i, id.Value, e.Value)
		}
		if mapValue(f, "depends_on") != nil {
			return nil, bad("final[%d] (%s): depends_on: the plan chains final tasks itself; remove it", i, id.Value)
		}
	}
	return p, nil
}

// checkLanes checks what lanes require of a profile.
func (p *Profile) checkLanes() error {
	if !p.Lanes {
		if p.InferDependencies {
			return errors.New("infer_dependencies: dependencies are inferred from each group's write area, which only lanes have; set lanes: true with group_writes, or leave infer_dependencies out")
		}
		if p.GroupWrites != nil {
			return errors.New("group_writes: a group's write area is for lanes; set lanes: true, or give every task the same area with task.writes")
		}
		return nil
	}
	var worktree bool
	if w := mapValue(p.Execution, "worktree"); w == nil || w.Decode(&worktree) != nil || !worktree {
		return errors.New("lanes: each group runs in a worktree of the run's own: set execution.worktree: true")
	}
	if mapValue(p.Task, "rollback") != nil {
		return errors.New("lanes: task.rollback cannot be combined with lanes; remove it")
	}
	for _, where := range []struct {
		name string
		node *yaml.Node
	}{{"task", p.Task}, {"execution", p.Execution}} {
		if mapValue(where.node, "assumption_approval") != nil {
			return fmt.Errorf("lanes: %s.assumption_approval cannot be combined with lanes (an approval of assumptions commits the run's tree); remove it", where.name)
		}
	}
	if checks := mapValue(p.Task, "checks"); checks != nil && checks.Kind == yaml.SequenceNode {
		for _, c := range checks.Content {
			if n := mapValue(c, "name"); n != nil && n.Value == ScopeCheck {
				return fmt.Errorf("task.checks: the name %q is the plan's own check with lanes; choose another", ScopeCheck)
			}
		}
	}
	return nil
}

func parseGroupWrites(node *yaml.Node) (map[int][]string, error) {
	if node.Kind != yaml.MappingNode {
		return nil, errors.New("group_writes: expected a mapping from group numbers to lists of path patterns")
	}
	out := map[int][]string{}
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		number, err := strconv.Atoi(key.Value)
		if key.Tag != "!!int" || err != nil || number < 0 || strconv.Itoa(number) != key.Value {
			return nil, fmt.Errorf("group_writes: line %d: expected a non-negative decimal group number, got %q", key.Line, key.Value)
		}
		if _, ok := out[number]; ok {
			return nil, fmt.Errorf("group_writes.%d: group number is given twice", number)
		}
		if value.Kind != yaml.SequenceNode || len(value.Content) == 0 {
			return nil, fmt.Errorf("group_writes.%d: expected a non-empty list of path patterns", number)
		}
		var globs []string
		for j, g := range value.Content {
			if g.Kind != yaml.ScalarNode || g.Value == "" {
				return nil, fmt.Errorf("group_writes.%d[%d]: expected a path pattern", number, j)
			}
			globs = append(globs, g.Value)
		}
		out[number] = globs
	}
	return out, nil
}

func parseGroupChecks(node *yaml.Node) ([]groupCheckSet, error) {
	if node.Kind != yaml.MappingNode {
		return nil, errors.New("group_checks: expected a mapping from group numbers to check lists")
	}
	var sets []groupCheckSet
	seen := map[int]bool{}
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		number, err := strconv.Atoi(key.Value)
		if key.Tag != "!!int" || err != nil || number < 0 || strconv.Itoa(number) != key.Value {
			return nil, fmt.Errorf("group_checks: line %d: expected a non-negative decimal group number, got %q", key.Line, key.Value)
		}
		if seen[number] {
			return nil, fmt.Errorf("group_checks.%d: group number is given twice", number)
		}
		seen[number] = true
		if value.Kind != yaml.SequenceNode {
			return nil, fmt.Errorf("group_checks.%d: expected a list of checks", number)
		}
		for i, check := range value.Content {
			if check.Kind != yaml.MappingNode {
				return nil, fmt.Errorf("group_checks.%d[%d]: expected a check mapping", number, i)
			}
		}
		sets = append(sets, groupCheckSet{number: number, checks: value.Content})
	}
	return sets, nil
}

// mapValue returns the value of key in a mapping node, or nil.
func mapValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// sharedNode returns the line of the first anchor, alias or merge key
// under n, or 0. A profile has none: an alias can name its own ancestor,
// and a merge key could bring in a field the plan owns unseen.
func sharedNode(n *yaml.Node) int {
	if n.Kind == yaml.AliasNode || n.Anchor != "" || n.Tag == "!!merge" {
		return max(n.Line, 1)
	}
	for _, ch := range n.Content {
		if line := sharedNode(ch); line > 0 {
			return line
		}
	}
	return 0
}

// clone copies a node without comments or positions. The node has no
// aliases (ParseProfile refuses them).
func clone(n *yaml.Node) *yaml.Node {
	if n == nil {
		return nil
	}
	c := &yaml.Node{Kind: n.Kind, Style: n.Style, Tag: n.Tag, Value: n.Value}
	for _, ch := range n.Content {
		c.Content = append(c.Content, clone(ch))
	}
	return c
}

func scalar(s string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s}
}

func mapping(kv ...*yaml.Node) *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: kv}
}

func boolean(b bool) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(b)}
}

func flowSeq(items ...*yaml.Node) *yaml.Node {
	return &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Style: yaml.FlowStyle, Content: items}
}
