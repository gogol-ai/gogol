package worktree

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strconv"
	"strings"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/guard"
)

// Reading a commit's files from git objects, for a cassette export: a run
// commit is one of the sources an attempt's tree is
// rebuilt from. Only objects are read; no ref, index or work tree file.

// TreeFile is gitmodel's record of one file of a commit's tree.
type TreeFile = gitmodel.TreeFile

// TreeFiles lists the files of commit in the repository of dir below
// prefix (slash-separated, "" for the whole tree), with paths relative to
// prefix.
func TreeFiles(ctx context.Context, dir, commit, prefix string) (map[string]TreeFile, error) {
	out, err := runc(ctx, dir, "ls-tree", "-r", "-z", "--full-tree", "--end-of-options", commit+"^{tree}")
	if err != nil {
		return nil, err
	}
	files := map[string]TreeFile{}
	for _, rec := range strings.Split(out, "\x00") {
		if rec == "" {
			continue
		}
		meta, p, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("git ls-tree: unexpected line %q", rec)
		}
		if prefix != "" {
			if !strings.HasPrefix(p, prefix+"/") {
				continue
			}
			p = strings.TrimPrefix(p, prefix+"/")
		}
		files[p] = TreeFile{Mode: f[0], Blob: f[2]}
	}
	return files, nil
}

// ReadBlobs reads the blobs named in ids from the repository of dir with
// one git cat-file process and calls fn with each blob's content, in the
// order given.
func ReadBlobs(ctx context.Context, dir string, ids []string, fn func(id string, data []byte) error) error {

	if len(ids) == 0 {
		return nil
	}
	cmd := exec.CommandContext(ctx, "git", append(append([]string{}, readConfig...), "cat-file", "--batch")...)
	cmd.Dir, cmd.Env = dir, gitEnv()
	var in bytes.Buffer
	for _, id := range ids {
		in.WriteString(id + "\n")
	}
	cmd.Stdin = &in
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	r := bufio.NewReader(stdout)
	readErr := func() error {
		for _, id := range ids {
			header, err := r.ReadString('\n')
			if err != nil {
				return fmt.Errorf("git cat-file: %v", err)
			}
			f := strings.Fields(header)
			if len(f) != 3 || f[1] != "blob" {
				return fmt.Errorf("git cat-file: %s is not a blob (%s)", id, strings.TrimSpace(header))
			}
			n, err := strconv.ParseInt(f[2], 10, 64)
			if err != nil {
				return fmt.Errorf("git cat-file: bad size in %q", strings.TrimSpace(header))
			}
			data := make([]byte, n)
			if _, err := io.ReadFull(r, data); err != nil {
				return fmt.Errorf("git cat-file: %v", err)
			}
			if _, err := r.ReadByte(); err != nil { // the newline after the content
				return fmt.Errorf("git cat-file: %v", err)
			}
			if err := fn(id, data); err != nil {
				return err
			}
		}
		return nil
	}()
	if readErr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return readErr
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("git cat-file: %s", strings.TrimSpace(stderr.String()+" "+err.Error()))
	}
	return nil
}

// TreeDiff lists the paths in which the files of commit below prefix
// (slash-separated, "" for the whole tree; paths relative to it) differ
// from snap, a scan of a working directory at that prefix, by what git
// keeps: content as a checkout writes it, the executable bit, a symlink's
// target. Paths skip names are left out on both sides, as
// are submodules. The result is sorted.
func TreeDiff(ctx context.Context, dir, commit, prefix string, snap *guard.Snapshot, skip func(string) bool) ([]string, error) {
	files, err := TreeFiles(ctx, dir, commit, prefix)
	if err != nil {
		return nil, err
	}
	diff := map[string]bool{}
	var blobs []string
	for p, f := range files {
		if skip != nil && skip(p) {
			continue
		}
		e, ok := snap.Files[p]
		switch {
		case f.Mode != "100644" && f.Mode != "100755" && f.Mode != "120000":
			continue // a submodule: not in a scan
		case !ok:
			diff[p] = true
		case (f.Mode == "120000") != (e.Link != ""):
			diff[p] = true
		case f.Mode != "120000" && (f.Mode == "100755") != (e.Mode&0o111 != 0):
			diff[p] = true
		default:
			blobs = append(blobs, f.Blob)
		}
	}
	for p := range snap.Files {
		if f, ok := files[p]; (!ok || (f.Mode != "100644" && f.Mode != "100755" && f.Mode != "120000")) && (skip == nil || !skip(p)) {
			diff[p] = true
		}
	}
	// Raw content first, one process for all; a file that differs raw is
	// read again as a checkout writes it (filters, end-of-line
	// conversion), one process each: few files are converted.
	raw := map[string][]byte{}
	if err := ReadBlobs(ctx, dir, uniq(blobs), func(id string, data []byte) error {
		raw[id] = data
		return nil
	}); err != nil {
		return nil, err
	}
	for p, f := range files {
		e, ok := snap.Files[p]
		data, read := raw[f.Blob]
		if !ok || !read || diff[p] || (skip != nil && skip(p)) {
			continue
		}
		if f.Mode == "120000" {
			if string(data) != e.Link {
				diff[p] = true
			}
			continue
		}
		if hexSHA256(data) == e.Hash {
			continue
		}
		name := p
		if prefix != "" {
			name = prefix + "/" + p
		}
		conv, err := smudged(ctx, dir, f.Blob, name)
		if err != nil {
			return nil, err
		}
		if hexSHA256(conv) != e.Hash {
			diff[p] = true
		}
	}
	out := make([]string, 0, len(diff))
	for p := range diff {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

func hexSHA256(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// smudged is the content of blob id as a checkout writes it at path.
func smudged(ctx context.Context, dir, id, path string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append(append([]string{}, readConfig...), "cat-file", "--filters", "--path="+path, id)...)
	cmd.Dir, cmd.Env = dir, gitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git cat-file --filters %s: %s", path, strings.TrimSpace(stderr.String()+" "+err.Error()))
	}
	return stdout.Bytes(), nil
}

func uniq(ids []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
