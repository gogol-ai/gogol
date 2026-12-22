//go:build unix

package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestServeGroups: a group of two members, one succeeded and one failed,
// as the API returns it and as gogol group list and group status print it.
// The server reads the members' states without writing them.
func TestServeGroups(t *testing.T) {
	g := newGroup(t,
		mem{id: "api", tasks: shTask("echo ok > out.txt")},
		mem{id: "web", deps: []string{"api"}, tasks: shTask("exit 1")})
	// A group's name is any text: it is shown as text.
	const evil = `<img src=x onerror=document.title='pwned'>`
	file, err := os.ReadFile(filepath.Join(g.wd, "group.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	g.write("grp/group.yaml", strings.Replace(string(file), "name: test", `name: "`+evil+`"`, 1))
	if out, code := g.start(""); code == 0 {
		t.Fatalf("group run succeeded with a failing member:\n%s", out)
	}
	status := g.status()
	list, _ := g.gogol("group", "list")
	memberDB := filepath.Join(g.stateOf(g.dir("web")), "state.db")
	before, err := os.Stat(memberDB)
	if err != nil {
		t.Fatal(err)
	}

	s := startServeWith(t, binary, g.env, g.wd, "--state-dir", g.stateDir())
	b, code := s.get(t, "/api/v1/groups")
	var groups struct {
		Groups []struct {
			GroupID string `json:"group_id"`
			Name    string `json:"name"`
			Status  string `json:"status"`
			Members int    `json:"members"`
		} `json:"groups"`
	}
	if code != 200 || json.Unmarshal([]byte(b), &groups) != nil || len(groups.Groups) != 1 {
		t.Fatalf("groups: %d %s", code, b)
	}
	if gr := groups.Groups[0]; gr.GroupID != g.id || gr.Members != 2 || !strings.Contains(list, gr.GroupID) || !strings.Contains(list, gr.Status) {
		t.Errorf("group list says\n%s\nAPI: %+v", list, gr)
	}

	b, code = s.get(t, "/api/v1/groups/"+g.id)
	var v struct {
		GroupID string `json:"group_id"`
		Status  string `json:"status"`
		Members []struct {
			ID        string `json:"id"`
			Status    string `json:"status"`
			RunID     string `json:"run_id"`
			RunStatus string `json:"run_status"`
			Dir       string `json:"dir"`
		} `json:"members"`
		Journal struct {
			Verified bool   `json:"verified"`
			Head     string `json:"head"`
		} `json:"journal"`
	}
	if code != 200 || json.Unmarshal([]byte(b), &v) != nil || len(v.Members) != 2 {
		t.Fatalf("group: %d %s", code, b)
	}
	if v.GroupID != g.id || !strings.Contains(status, "Status:   "+v.Status+"\n") ||
		!v.Journal.Verified || !strings.Contains(status, "head "+v.Journal.Head) {
		t.Errorf("group status says\n%s\nAPI: %s", status, b)
	}
	want := map[string]string{"api": "succeeded", "web": "failed"}
	for _, m := range v.Members {
		if m.RunID != g.run(m.ID) || m.RunStatus != want[m.ID] || !strings.HasPrefix(m.Status, want[m.ID]) || m.Dir != g.dir(m.ID) {
			t.Errorf("member %s: %+v", m.ID, m)
		}
		if line := "  " + m.ID; !strings.Contains(status, line+strings.Repeat(" ", 13-len(m.ID))+m.Status+"  run "+m.RunID+"\n") {
			t.Errorf("member %s: group status says\n%s\nAPI: %q", m.ID, status, m.Status)
		}
	}
	if _, code := s.get(t, "/api/v1/groups/group-20260101-000000-abcdef"); code != 404 {
		t.Errorf("unknown group: %d", code)
	}
	if chrome := browserPath(); chrome != "" {
		for _, page := range []string{"groups", "group/" + g.id} {
			d := consoleDOM(t, chrome, s, page)
			if strings.Contains(d, "<title>pwned") || strings.Contains(d, "<img") || !strings.Contains(d, "&lt;img src=x") || !strings.Contains(d, g.id) {
				t.Errorf("%s: markup rendered or text missing:\n%s", page, d)
			}
			if page != "groups" && (!strings.Contains(d, g.run("web")) || !strings.Contains(d, ">failed<")) {
				t.Errorf("%s: the members are not shown:\n%s", page, d)
			}
		}
	}
	if after, err := os.Stat(memberDB); err != nil || !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Errorf("the server changed a member's database: %v %v", before, after)
	}
}
