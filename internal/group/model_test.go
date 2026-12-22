package group_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/group"
)

// A launch recorded before snapshots has no snapshot path, and a record
// without one is written as before.
func TestDepRecordSnapshot(t *testing.T) {
	var old group.DepRecord
	if err := json.Unmarshal([]byte(`{"member":"api","run_id":"r1","journal_head":"h","tree_sha256":"t","dir":"/w"}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.Snapshot != "" || old.Dir != "/w" {
		t.Errorf("%+v", old)
	}
	b, err := json.Marshal(old)
	if err != nil || strings.Contains(string(b), "snapshot") {
		t.Errorf("%s %v", b, err)
	}
	b, err = json.Marshal(group.DepRecord{Member: "api", Snapshot: "/s/api"})
	if err != nil || !strings.Contains(string(b), `"snapshot":"/s/api"`) {
		t.Errorf("%s %v", b, err)
	}
}
