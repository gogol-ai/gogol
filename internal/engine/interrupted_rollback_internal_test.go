//go:build unix

package engine

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/runmodel"

	"github.com/gogol-ai/gogol/internal/snapshot"
)

func TestCheckIntentStart(t *testing.T) {
	base := &snapshot.Snapshot{Files: map[string]snapshot.Entry{}}
	cp := &runmodel.Checkpoint{Branch: "b", Head: "h"}
	intent := runmodel.RollbackRecord{Checkpoint: &runmodel.Checkpoint{Branch: "b", Head: "h"}, BaseTreeSHA256: base.Hash()}
	if f := checkIntentStart(intent, cp, base, nil); f != nil {
		t.Fatalf("the recorded start: %+v, want none", f)
	}
	if f := checkIntentStart(intent, nil, nil, errors.New("gone")); f == nil || f.step != runmodel.RollbackStepValidation ||
		f.msg != "the attempt's checkpoint or copy can no longer be read: gone" {
		t.Errorf("unreadable start: %+v", f)
	}
	for name, rb := range map[string]runmodel.RollbackRecord{
		"no checkpoint": {BaseTreeSHA256: base.Hash()},
		"other head":    {Checkpoint: &runmodel.Checkpoint{Branch: "b", Head: "x"}, BaseTreeSHA256: base.Hash()},
		"other branch":  {Checkpoint: &runmodel.Checkpoint{Branch: "x", Head: "h"}, BaseTreeSHA256: base.Hash()},
		"other copy":    {Checkpoint: &runmodel.Checkpoint{Branch: "b", Head: "h"}, BaseTreeSHA256: "x"},
	} {
		f := checkIntentStart(rb, cp, base, nil)
		if f == nil || f.step != runmodel.RollbackStepValidation || !strings.Contains(f.msg, "is not the one its rollback intent recorded") {
			t.Errorf("%s: %+v", name, f)
		}
	}
}

func TestAfterEarlierRestore(t *testing.T) {
	dir := t.TempDir()
	differing := []string{"a", "b"}
	validation := &rollbackFailure{step: runmodel.RollbackStepValidation, msg: "m"}
	restore := &rollbackFailure{step: runmodel.RollbackStepRestore, msg: "m", notRestored: []string{"a"}}
	if f := afterEarlierRestore(dir, differing, validation); f != validation {
		t.Errorf("without a marker: %+v, want the failure unchanged", f)
	}
	if err := os.WriteFile(filepath.Join(dir, restoringName), []byte("h\nt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if f := afterEarlierRestore(dir, differing, restore); f != restore {
		t.Errorf("a restore failure: %+v, want it unchanged", f)
	}
	f := afterEarlierRestore(dir, differing, validation)
	want := &rollbackFailure{step: runmodel.RollbackStepRestore, notRestored: differing,
		msg: "the restore an earlier resume began cannot go on, so the tree may be partially restored: m"}
	if !reflect.DeepEqual(f, want) {
		t.Errorf("after an earlier restore: %+v, want %+v", f, want)
	}
}
