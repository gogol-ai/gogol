package cassette

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// RehashResult is what Rehash changed.
type RehashResult struct {
	OldID, NewID string
	// Changes lists each changed, added or removed file, one line each.
	Changes []string
}

// recordingFile matches the files of a recording directory.
var recordingFile = regexp.MustCompile(`^attempts/(` + idExpr + `)\.([1-9][0-9]*)/(review/)?(recording\.json|prompt\.md|stdout\.log|stderr\.log|delta\.json)$`)

// Rehash recomputes the hash of every file of the cassette in dir after a
// hand edit, marks it as edited (format 2, or 4 while a recording holds
// metering data of the live spend stop) and writes its manifest in place.
// Nothing else of the manifest changes. A cassette that holds
// a link, a file outside the layout, a misnamed blob or a recording that
// does not parse is refused (*RefusedError) and left as it was, as is one
// that does not open once re-hashed.
func Rehash(dir string) (*RehashResult, error) {
	mpath := filepath.Join(dir, ManifestName)
	raw, m, err := readRehashManifest(dir, mpath)
	if err != nil {
		return nil, err
	}
	files, metered, err := hashFiles(dir)
	if err != nil {
		return nil, err
	}
	changes := fileChanges(m.Files, files)
	m.Files = files
	m.Edited = true
	m.Format = formatOf(true, metered)
	out, err := json.MarshalIndent(&m, "", "  ")
	if err != nil {
		return nil, err
	}
	out = append(out, '\n')
	if err := writeAtomic(mpath, out); err != nil {
		return nil, err
	}
	if _, err := Open(dir); err != nil {
		if rerr := writeAtomic(mpath, raw); rerr != nil {
			return nil, fmt.Errorf("the re-hashed cassette does not open (%v), and its manifest could not be put back: %v", err, rerr)
		}
		return nil, refused("the re-hashed cassette would not open, so its manifest was left as it was: %v", err)
	}
	return &RehashResult{OldID: sha256Hex(raw), NewID: sha256Hex(out), Changes: changes}, nil
}

// readRehashManifest reads the manifest at mpath, refusing one this gogol
// cannot read.
func readRehashManifest(dir, mpath string) ([]byte, *Manifest, error) {
	raw, err := readRegular(mpath, 0)
	if err != nil {
		return nil, nil, refused("cassette %s: %s: %v", dir, ManifestName, err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, nil, refused("cassette %s: %s is not a cassette manifest: %v", dir, ManifestName, err)
	}
	if known, _, _ := knownFormat(m.Format); !known {
		return nil, nil, refused("cassette %s: format %d, this gogol reads formats %s", dir, m.Format, formatList())
	}
	return raw, &m, nil
}

// hashFiles hashes every file of the cassette in dir but its manifest,
// refusing a link, a file outside the layout, a misnamed blob or a
// recording that does not parse. The format follows what the recordings
// hold once edited: metered while any of them holds metering data of the
// live spend stop.
func hashFiles(dir string) (files map[string]string, metered bool, err error) {
	files = map[string]string{}
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		switch {
		case name == ".":
			return nil
		case d.Type()&fs.ModeSymlink != 0:
			return refused("cassette %s: %s is a symbolic link; a cassette holds regular files only", dir, name)
		case d.IsDir():
			return nil
		case !d.Type().IsRegular():
			return refused("cassette %s: %s is not a regular file", dir, name)
		case name == ManifestName:
			return nil
		}
		b, err := readCassetteFile(dir, p, name, d)
		if err != nil {
			return err
		}
		sum := sha256Hex(b)
		m, err := checkLayout(dir, name, b, sum)
		if err != nil {
			return err
		}
		metered = metered || m
		files[name] = sum
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return files, metered, nil
}

// readCassetteFile reads file name of the cassette in dir.
func readCassetteFile(dir, p, name string, d fs.DirEntry) ([]byte, error) {
	var limit int64
	if strings.HasPrefix(name, checksDir+"/") {
		// Refused before it is read: a check output has a size limit.
		if fi, err := d.Info(); err != nil {
			return nil, err
		} else if fi.Size() > MaxCheckOutput {
			return nil, refused("cassette %s: %s is %d bytes; a check output is at most %d", dir, name, fi.Size(), MaxCheckOutput)
		}
		limit = MaxCheckOutput
	}
	b, err := readRegular(p, limit)
	if err != nil {
		return nil, refused("cassette %s: %s: %v", dir, name, err)
	}
	return b, nil
}

// checkLayout refuses file name, with content b of hash sum, if it is not
// in the cassette layout; metered reports a recording that holds metering
// data of the live spend stop.
func checkLayout(dir, name string, b []byte, sum string) (metered bool, err error) {
	switch {
	case name == WorkflowName:
	case strings.HasPrefix(name, blobsDir+"/"):
		if base := path.Base(name); path.Dir(name) != blobsDir || !hexSHA256.MatchString(base) {
			return false, refused("cassette %s: %s is not a blob of the cassette layout (blobs/<sha256>)", dir, name)
		} else if base != sum {
			return false, refused("cassette %s: the blob %s has content with sha256 %s; a blob is named by its content", dir, name, short(sum))
		}
	case checkFilePath.MatchString(name):
	case recordingFile.MatchString(name):
		if mm := recordingFile.FindStringSubmatch(name); mm[3] != "" && mm[4] == deltaName {
			return false, refused("cassette %s: %s: a review has no delta", dir, name)
		}
		if path.Base(name) == recordingName {
			var rec Recording
			if err := json.Unmarshal(b, &rec); err != nil {
				return false, refused("cassette %s: %s does not parse: %v", dir, name, err)
			}
			return rec.End.metered(), nil
		}
	default:
		return false, refused("cassette %s: %s is outside the cassette layout (workflow.json, attempts/<task>.<n>/..., blobs/<sha256>, checks/<task>.<n>/<check>/stdout.log or stderr.log)", dir, name)
	}
	return false, nil
}

// fileChanges lists each changed, added or removed file, by name.
func fileChanges(old, cur map[string]string) []string {
	var changes []string
	names := map[string]bool{}
	for n := range cur {
		names[n] = true
	}
	for n := range old {
		names[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, n := range sorted {
		o, had := old[n]
		c, has := cur[n]
		switch {
		case had && !has:
			changes = append(changes, "removed "+n)
		case !had && has:
			changes = append(changes, "added "+n)
		case o != c:
			changes = append(changes, "changed "+n)
		}
	}
	return changes
}

// writeAtomic replaces a file through a temporary file and a rename.
func writeAtomic(p string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".tmp-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
