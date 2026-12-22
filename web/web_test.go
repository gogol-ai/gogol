//go:build unix

package web_test

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/web"
)

// assets is every embedded file, by name.
func assets(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := fs.WalkDir(web.FS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(web.FS, path)
		out[path] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if out["index.html"] == "" || out["app.js"] == "" {
		t.Fatalf("index.html or app.js not embedded: %v", out)
	}
	return out
}

// TestConsoleTalksOnlyToAPI keeps the console a client of the HTTP API
// under /api/v1/ and nothing else: every request is a fetch of a path
// starting with /api/v1/ on the page's own origin, and no other way to
// reach a server is used.
func TestConsoleTalksOnlyToAPI(t *testing.T) {
	fetch := regexp.MustCompile(`\bfetch\(\s*`)
	forbidden := []string{"XMLHttpRequest", "EventSource(", "WebSocket", "sendBeacon", "importScripts", "import(", "url(", "https:", "//localhost", "//127.", "@import"}
	// The SVG namespace is a name, not a request.
	const svgNS = `"http://www.w3.org/2000/svg"`
	calls := 0
	for name, src := range assets(t) {
		for _, loc := range fetch.FindAllStringIndex(src, -1) {
			calls++
			if rest := src[loc[1]:]; !strings.HasPrefix(rest, `"/api/v1`) {
				line := strings.Count(src[:loc[0]], "\n") + 1
				t.Errorf("%s:%d: fetch of something other than a literal \"/api/v1...\" path", name, line)
			}
		}
		code := strings.ReplaceAll(src, svgNS, "")
		if strings.Contains(code, "http:") {
			t.Errorf("%s: contains an absolute http: URL", name)
		}
		for _, f := range forbidden {
			if strings.Contains(code, f) {
				t.Errorf("%s contains %q", name, f)
			}
		}
	}
	if calls == 0 {
		t.Fatal("no fetch found: the test no longer sees how the console calls the API")
	}
}

// TestConsolePageLoadsOnlyItsOwnFiles: index.html loads scripts and styles
// from the embedded files only.
func TestConsolePageLoadsOnlyItsOwnFiles(t *testing.T) {
	files := assets(t)
	ref := regexp.MustCompile(`\b(?:src|href)="([^"#][^"]*)"`)
	for _, m := range ref.FindAllStringSubmatch(files["index.html"], -1) {
		if _, ok := files[m[1]]; !ok {
			t.Errorf("index.html loads %q, which is not an embedded file", m[1])
		}
	}
}
