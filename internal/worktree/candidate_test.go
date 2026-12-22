package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseGitVersion(t *testing.T) {
	for _, c := range []struct {
		out          string
		major, minor int
		ok           bool
	}{
		{"git version 2.56.1\n", 2, 56, true},
		{"git version 2.37.0", 2, 37, false},
		{"git version 2.38.0.windows.1", 2, 38, true},
		{"git version 2.39.3 (Apple Git-146)", 2, 39, true},
		{"git version 3.0", 3, 0, true},
	} {
		ma, mi, err := ParseGitVersion(c.out)
		if err != nil || ma != c.major || mi != c.minor {
			t.Errorf("%q: %d.%d %v", c.out, ma, mi, err)
		}
		err = versionAtLeast(c.out, MinGitMajor, MinGitMinor)
		if (err == nil) != c.ok {
			t.Errorf("%q at least 2.38: %v", c.out, err)
		}
		if err != nil && (!errors.Is(err, ErrGitTooOld) || !strings.Contains(err.Error(), "2.38")) {
			t.Errorf("%q: error %v", c.out, err)
		}
	}
	if _, _, err := ParseGitVersion("not git"); err == nil {
		t.Error("garbage parsed")
	}
	if err := GitVersionAtLeast(context.Background(), 1, 0); err != nil {
		t.Errorf("installed git: %v", err)
	}
}

// mergeRepo is commitRepo with one operator commit on main and one run
// commit on the branch, each changing what change[side] says.
func mergeRepo(t *testing.T, op, runSide func(dir string)) (top, root, branch, head, tip string) {
	t.Helper()
	top, root, branch = commitRepo(t)
	op(top)
	head = opCommit(t, top, "op")
	runSide(root)
	tip = runCommit(t, root, branch, "one")
	return
}

// fullState is repoState of the operator's checkout and of the worktree.
func fullState(t *testing.T, top, root string) string {
	return repoState(t, top, top) + "\n---\n" + repoState(t, top, root)
}

func TestMergeTree(t *testing.T) {
	ctx := context.Background()
	t.Run("disjoint", func(t *testing.T) {
		top, root, _, head, tip := mergeRepo(t,
			func(d string) { write(t, d, "op.txt", "op\n") },
			func(d string) { write(t, d, "src/b.txt", "run\n") })
		before := fullState(t, top, root)
		tree, conflicts, err := MergeTree(ctx, top, head, tip)
		if err != nil || conflicts != nil || tree == "" {
			t.Fatalf("%q %v %v", tree, conflicts, err)
		}
		ls := git(t, top, "ls-tree", "-r", "--name-only", tree)
		if !strings.Contains(ls, "op.txt") || git(t, top, "cat-file", "blob", tree+":src/b.txt") != "run" {
			t.Errorf("merged tree:\n%s", ls)
		}
		if after := fullState(t, top, root); after != before {
			t.Errorf("merge-tree changed the repository:\n%s\n---\n%s", before, after)
		}
	})
	for name, c := range map[string]struct {
		op, run func(t *testing.T, d string)
		path    string
	}{
		"same line": {
			op:   func(t *testing.T, d string) { write(t, d, "a.txt", "op\n") },
			run:  func(t *testing.T, d string) { write(t, d, "a.txt", "run\n") },
			path: "a.txt",
		},
		"add/add": {
			op:   func(t *testing.T, d string) { write(t, d, "new.txt", "op\n") },
			run:  func(t *testing.T, d string) { write(t, d, "new.txt", "run\n") },
			path: "new.txt",
		},
		"modify/delete": {
			op:   func(t *testing.T, d string) { os.Remove(filepath.Join(d, "a.txt")) },
			run:  func(t *testing.T, d string) { write(t, d, "a.txt", "run\n") },
			path: "a.txt",
		},
	} {
		t.Run(name, func(t *testing.T) {
			top, root, _, head, tip := mergeRepo(t, func(d string) { c.op(t, d) }, func(d string) { c.run(t, d) })
			before := fullState(t, top, root)
			_, conflicts, err := MergeTree(ctx, top, head, tip)
			if err != nil || !slices.Equal(conflicts, []string{c.path}) {
				t.Fatalf("%v %v", conflicts, err)
			}
			if after := fullState(t, top, root); after != before {
				t.Errorf("merge-tree changed the repository")
			}
		})
	}
	t.Run("rename on one side", func(t *testing.T) {
		top, root, _, head, tip := mergeRepo(t,
			func(d string) { write(t, d, "a.txt", "a\nmore from op\n") },
			func(d string) { os.Rename(filepath.Join(d, "src/b.txt"), filepath.Join(d, "src/c.txt")) })
		_ = root
		tree, conflicts, err := MergeTree(ctx, top, head, tip)
		if err != nil || conflicts != nil {
			t.Fatalf("%v %v", conflicts, err)
		}
		ls := git(t, top, "ls-tree", "-r", "--name-only", tree)
		if strings.Contains(ls, "src/b.txt") || !strings.Contains(ls, "src/c.txt") || git(t, top, "cat-file", "blob", tree+":a.txt") != "a\nmore from op" {
			t.Errorf("merged tree:\n%s", ls)
		}
	})
	t.Run("unknown commit", func(t *testing.T) {
		top, _, _ := commitRepo(t)
		if _, _, err := MergeTree(ctx, top, "HEAD", strings.Repeat("0", 40)); err == nil {
			t.Error("no error")
		}
	})
}

func TestCandidateMessage(t *testing.T) {
	anchor := strings.Repeat("cd", 32)
	m := CandidateMessage{Run: "r1", Kind: KindSquash, TreeSHA256: anchor}
	want := "gogol: squash run r1\n\nGogol-Run: r1\nGogol-Kind: squash\nGogol-Tree-SHA256: " + anchor + "\n"
	if m.String() != want || (CandidateMessage{Run: "r1", Kind: KindSquash, TreeSHA256: anchor}).String() != m.String() {
		t.Errorf("message %q", m.String())
	}
	if got := (CandidateMessage{Run: "r1", Kind: KindMerge, TreeSHA256: anchor}).String(); !strings.HasPrefix(got, "gogol: merge run r1\n") {
		t.Errorf("merge message %q", got)
	}
	tr := parseTrailers("tree x\n\n" + m.String())
	if k, ok := IsCandidateCommit(tr, "r1"); !ok || k != KindSquash {
		t.Errorf("not a candidate: %v", tr)
	}
	if _, ok := IsCandidateCommit(tr, "r2"); ok {
		t.Error("another run's candidate matched")
	}
	if Names(tr, "r1", "", 0) || IsLandCommit(tr, "r1") || IsVerifySnapshot(tr, "r1") {
		t.Error("a candidate is taken for a run commit, land commit or snapshot")
	}
	for _, other := range []string{msg("t", 1).String(), LandMessage{Run: "r1"}.String(), SnapshotMessage{Run: "r1"}.String()} {
		if _, ok := IsCandidateCommit(parseTrailers("tree x\n\n"+other), "r1"); ok {
			t.Errorf("%q taken for a candidate", other)
		}
	}
}

func TestCommitTreeCandidate(t *testing.T) {
	ctx := context.Background()
	top, root, _, head, tip := mergeRepo(t,
		func(d string) { write(t, d, "op.txt", "op\n") },
		func(d string) { write(t, d, "src/b.txt", "run\n") })
	tree, _, err := MergeTree(ctx, top, head, tip)
	if err != nil {
		t.Fatal(err)
	}
	before := fullState(t, top, root)
	m := CandidateMessage{Run: "r1", Kind: KindMerge, TreeSHA256: strings.Repeat("ab", 32)}
	when := time.Date(2026, 12, 13, 9, 0, 0, 0, time.FixedZone("", 3600))
	c1, err := CommitTreeCandidate(ctx, top, tree, []string{head, tip}, m, when)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := CommitTreeCandidate(ctx, top, tree, []string{head, tip}, m, when)
	if err != nil || c1 != c2 {
		t.Fatalf("not deterministic: %s %s %v", c1, c2, err)
	}
	if after := fullState(t, top, root); after != before {
		t.Error("a candidate moved a ref or wrote a reflog")
	}
	if refs := git(t, top, "for-each-ref", "--contains", c1); refs != "" {
		t.Errorf("reachable from %s", refs)
	}
	got := git(t, top, "show", "-s", "--format=%an <%ae>|%cn <%ce>|%aI|%cI|%P|%T", c1)
	want := "gogol <gogol@localhost.invalid>|gogol <gogol@localhost.invalid>|2026-12-13T09:00:00+01:00|2026-12-13T09:00:00+01:00|" + head + " " + tip + "|" + tree
	if got != want {
		t.Errorf("commit %s\nwant   %s", got, want)
	}
	d, err := CommitterDate(ctx, top, c1)
	if err != nil || !d.Equal(when) || d.Format("-0700") != "+0100" {
		t.Errorf("committer date %v %v", d, err)
	}
}

func TestCandidateDate(t *testing.T) {
	early := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	late := time.Date(2026, 6, 1, 0, 0, 0, 0, time.FixedZone("", -7200))
	if got := CandidateDate(early, late); !got.Equal(late) || got.Format("-0700") != "-0200" {
		t.Errorf("head later: %v", got)
	}
	if got := CandidateDate(late, early); !got.Equal(late) {
		t.Errorf("anchor later: %v", got)
	}
}

func TestFindCandidate(t *testing.T) {
	ctx := context.Background()
	top, root, _, head, tip := mergeRepo(t,
		func(d string) { write(t, d, "op.txt", "op\n") },
		func(d string) { write(t, d, "src/b.txt", "run\n") })
	_ = root
	base := git(t, top, "rev-parse", "HEAD~1")
	tree, _, err := MergeTree(ctx, top, head, tip)
	if err != nil {
		t.Fatal(err)
	}
	c, err := CommitTreeCandidate(ctx, top, tree, []string{head}, CandidateMessage{Run: "r1", Kind: KindSquash}, at)
	if err != nil {
		t.Fatal(err)
	}
	git(t, top, "merge", "-q", "--ff-only", c)
	write(t, top, "later.txt", "later\n")
	opCommit(t, top, "later")
	if sha, kind, ok, err := FindCandidate(ctx, top, base, "HEAD", "r1"); err != nil || !ok || sha != c || kind != KindSquash {
		t.Errorf("found %s %s %v %v", sha, kind, ok, err)
	}
	if _, _, ok, err := FindCandidate(ctx, top, base, "HEAD", "r2"); err != nil || ok {
		t.Errorf("another run's candidate found: %v %v", ok, err)
	}
	if _, _, ok, err := FindCandidate(ctx, top, c, "HEAD", "r1"); err != nil || ok {
		t.Errorf("found below the base: %v %v", ok, err)
	}
}

func TestRemoveWithSquashLanding(t *testing.T) {
	ctx := context.Background()
	// squashLanded is a branch landed into main by a gogol squash commit,
	// then a path the branch changed changed again on main.
	squashLanded := func(t *testing.T) (top, root, branch, base, tip, squash string) {
		top, root, branch, head, tip := mergeRepo(t,
			func(d string) { write(t, d, "op.txt", "op\n") },
			func(d string) { write(t, d, "src/b.txt", "run\n") })
		base = git(t, top, "rev-parse", "HEAD~1")
		tree, _, err := MergeTree(ctx, top, head, tip)
		if err != nil {
			t.Fatal(err)
		}
		squash, err = CommitTreeCandidate(ctx, top, tree, []string{head}, CandidateMessage{Run: "r1", Kind: KindSquash}, at)
		if err != nil {
			t.Fatal(err)
		}
		git(t, top, "merge", "-q", "--ff-only", squash)
		write(t, top, "src/b.txt", "changed again on main\n")
		opCommit(t, top, "again")
		return top, root, branch, base, tip, squash
	}
	t.Run("deleted by the record", func(t *testing.T) {
		top, root, branch, base, tip, squash := squashLanded(t)
		res, err := RemoveWith(ctx, root, branch, RemoveOptions{BaseCommit: base, From: top,
			Landed: &Landing{Commit: squash, Branch: "main", Mode: KindSquash, Source: tip}})
		if err != nil || !res.BranchDeleted || res.Proof != ProofLanded || res.Landed.Mode != KindSquash {
			t.Fatalf("%v %+v", err, res)
		}
	})
	t.Run("squash commit reset away", func(t *testing.T) {
		top, root, branch, base, tip, squash := squashLanded(t)
		git(t, top, "reset", "-q", "--hard", base)
		res, err := RemoveWith(ctx, root, branch, RemoveOptions{BaseCommit: base, From: top,
			Landed: &Landing{Commit: squash, Branch: "main", Mode: KindSquash, Source: tip}})
		if err != nil || res.BranchDeleted || res.Proof != "" || !strings.Contains(res.BranchKept, "land record") {
			t.Fatalf("%v %+v", err, res)
		}
	})
	t.Run("source is not the tip", func(t *testing.T) {
		top, root, branch, base, _, squash := squashLanded(t)
		res, err := RemoveWith(ctx, root, branch, RemoveOptions{BaseCommit: base, From: top,
			Landed: &Landing{Commit: squash, Branch: "main", Mode: KindSquash, Source: base}})
		if err != nil || res.BranchDeleted {
			t.Fatalf("%v %+v", err, res)
		}
	})
	t.Run("merge landing by branch -d", func(t *testing.T) {
		top, root, branch, head, tip := mergeRepo(t,
			func(d string) { write(t, d, "op.txt", "op\n") },
			func(d string) { write(t, d, "src/b.txt", "run\n") })
		base := git(t, top, "rev-parse", "HEAD~1")
		tree, _, err := MergeTree(ctx, top, head, tip)
		if err != nil {
			t.Fatal(err)
		}
		c, err := CommitTreeCandidate(ctx, top, tree, []string{head, tip}, CandidateMessage{Run: "r1", Kind: KindMerge}, at)
		if err != nil {
			t.Fatal(err)
		}
		git(t, top, "merge", "-q", "--ff-only", c)
		res, err := RemoveWith(ctx, root, branch, RemoveOptions{BaseCommit: base, From: top,
			Landed: &Landing{Commit: c, Branch: "main", Mode: KindMerge, Source: tip}})
		if err != nil || !res.BranchDeleted || res.Proof != ProofMerged {
			t.Fatalf("%v %+v", err, res)
		}
	})
}
