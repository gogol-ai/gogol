package group_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/group"
)

func ids(ms []group.Member) string {
	var out []string
	for _, m := range ms {
		out = append(out, m.ID)
	}
	return strings.Join(out, ",")
}

func TestParsePaths(t *testing.T) {
	f, err := group.Parse([]byte(`
version: v1
name: add-x
members:
  - id: api
    dir: ../api
    workflow: plans/x.yaml
  - {id: web, dir: /abs/web, workflow: /abs/elsewhere/w.yaml, depends_on: [api]}
`), "/work/groups/g.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if f.Path != "/work/groups/g.yaml" || f.Name != "add-x" || len(f.Members) != 2 {
		t.Fatalf("%+v", f)
	}
	if m := f.Members[0]; m.Dir != "/work/api" || m.Workflow != "/work/api/plans/x.yaml" {
		t.Errorf("%+v", m)
	}
	if m := f.Members[1]; m.Dir != "/abs/web" || m.Workflow != "/abs/elsewhere/w.yaml" || ids(nil) != "" || m.DependsOn[0] != "api" {
		t.Errorf("%+v", m)
	}
}

func TestParseRejections(t *testing.T) {
	head := "version: v1\nname: g\n"
	for name, tc := range map[string]struct{ body, want string }{
		"not yaml":            {"version: [", "not valid YAML"},
		"not a mapping":       {"- a\n", "must be a mapping"},
		"version":             {"version: v2\nname: g\nmembers: [{id: a, dir: a, workflow: w}]\n", `version must be "v1"`},
		"no version":          {"name: g\nmembers: [{id: a, dir: a, workflow: w}]\n", `version must be "v1"`},
		"no name":             {"version: v1\nmembers: [{id: a, dir: a, workflow: w}]\n", "name is required"},
		"unknown top key":     {head + "extra: 1\nmembers: [{id: a, dir: a, workflow: w}]\n", `unknown key "extra"`},
		"no members":          {head, "members must be a non-empty list"},
		"empty members":       {head + "members: []\n", "members must be a non-empty list"},
		"bad id":              {head + "members: [{id: Api_v2, dir: a, workflow: w}]\n", `member "Api_v2": id must match [a-z][a-z0-9-]*`},
		"no id":               {head + "members: [{dir: a, workflow: w}]\n", "member 1: id is required"},
		"repeated id":         {head + "members: [{id: a, dir: a, workflow: w}, {id: a, dir: b, workflow: w}]\n", `member "a": the id is used by more than one member`},
		"unknown key":         {head + "members: [{id: a, dir: a, workflow: w, branch: main}]\n", `member "a": unknown key "branch"`},
		"no dir":              {head + "members: [{id: a, workflow: w}]\n", `member "a": dir is required`},
		"no workflow":         {head + "members: [{id: a, dir: a}]\n", `member "a": workflow is required`},
		"unknown dep":         {head + "members: [{id: a, dir: a, workflow: w, depends_on: [b]}]\n", `member "a": depends_on names "b", which is not a member`},
		"self dep":            {head + "members: [{id: a, dir: a, workflow: w, depends_on: [a]}]\n", `member "a": depends on itself`},
		"repeated dep":        {head + "members: [{id: b, dir: b, workflow: w}, {id: a, dir: a, workflow: w, depends_on: [b, b]}]\n", `more than once`},
		"deps not a list":     {head + "members: [{id: a, dir: a, workflow: w, depends_on: b}]\n", "depends_on must be a list"},
		"member not a map":    {head + "members: [a]\n", "member 1: must be a mapping"},
		"repeated top key":    {head + "name: h\nmembers: [{id: a, dir: a, workflow: w}]\n", `key "name" is given more than once`},
		"repeated member key": {head + "members: [{id: a, dir: a, dir: b, workflow: w}]\n", `member "a": key "dir" is given more than once`},
		"number for a name":   {"version: v1\nname: 123\nmembers: [{id: a, dir: a, workflow: w}]\n", "name must be a non-empty string"},
		"mapping for a name":  {"version: v1\nname: {a: b}\nmembers: [{id: a, dir: a, workflow: w}]\n", "name must be a non-empty string"},
		"number for a dir":    {head + "members: [{id: a, dir: 1, workflow: w}]\n", `member "a": dir must be a string`},
		"list for a workflow": {head + "members: [{id: a, dir: a, workflow: [w]}]\n", `member "a": workflow must be a string`},
		"boolean for an id":   {head + "members: [{id: true, dir: a, workflow: w}]\n", "id must be a string"},
		"number in deps":      {head + "members: [{id: b, dir: b, workflow: w}, {id: a, dir: a, workflow: w, depends_on: [1]}]\n", "depends_on must be a list of member ids"},
		"null version":        {"version:\nname: g\nmembers: [{id: a, dir: a, workflow: w}]\n", `version must be "v1"`},
		"two documents":       {head + "members: [{id: a, dir: a, workflow: w}]\n---\nversion: v1\n", "one YAML document"},
		"empty dir":           {head + "members: [{id: a, dir: '', workflow: w}]\n", `member "a": dir must not be empty`},
		"cycle": {head + "members: [{id: a, dir: a, workflow: w, depends_on: [b]}, {id: b, dir: b, workflow: w, depends_on: [a]}]\n",
			`member "a": dependency cycle: a -> b -> a`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := group.Parse([]byte(tc.body), "dir/g.yaml")
			var ve *group.ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("err = %v", err)
			}
			abs, _ := filepath.Abs("dir/g.yaml")
			if !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), abs+": ") {
				t.Errorf("%v\nlacks %q or the file", err, tc.want)
			}
		})
	}
}

func TestOrder(t *testing.T) {
	m := func(id string, deps ...string) group.Member { return group.Member{ID: id, DependsOn: deps} }
	for name, tc := range map[string]struct {
		in   []group.Member
		want string
	}{
		"file order breaks ties":  {[]group.Member{m("api"), m("web", "api"), m("docs", "api")}, "api,web,docs"},
		"dependency listed later": {[]group.Member{m("web", "api"), m("api")}, "api,web"},
		"independent":             {[]group.Member{m("b"), m("a"), m("c")}, "b,a,c"},
		"earlier becomes ready":   {[]group.Member{m("x", "z"), m("y"), m("z")}, "y,z,x"},
		"chain":                   {[]group.Member{m("docs", "web"), m("web", "api-v2"), m("api-v2")}, "api-v2,web,docs"},
	} {
		t.Run(name, func(t *testing.T) {
			for range 3 {
				if got := ids(group.Order(tc.in)); got != tc.want {
					t.Errorf("order %s, want %s", got, tc.want)
				}
			}
		})
	}
}

func TestTransitiveAndVariables(t *testing.T) {
	ms := []group.Member{{ID: "api-v2"}, {ID: "web", DependsOn: []string{"api-v2"}}, {ID: "docs", DependsOn: []string{"web"}},
		{ID: "other", DependsOn: []string{"api-v2"}}}
	for id, want := range map[string]string{"api-v2": "", "web": "api-v2", "docs": "api-v2,web", "other": "api-v2"} {
		if got := strings.Join(group.Transitive(ms, id), ","); got != want {
			t.Errorf("Transitive(%s) = %s, want %s", id, got, want)
		}
	}
	for id, want := range map[string]string{"api": "GOGOL_GROUP_DIR_API", "api-v2": "GOGOL_GROUP_DIR_API_V2", "a1-b-c": "GOGOL_GROUP_DIR_A1_B_C"} {
		if got := group.DirVar(id); got != want {
			t.Errorf("DirVar(%s) = %s", id, got)
		}
	}
}
