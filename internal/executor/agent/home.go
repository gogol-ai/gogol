//go:build unix

package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/gogol-ai/gogol/internal/runner"
)

// prepareHome checks and fills the home gogol gives a program of profile
// p, before every attempt of the role it belongs to. A non-empty refusal
// says why the attempt may not start: the home holds what would make the
// program run commands, or anything gogol did not put there and the
// program was not recorded writing. err is a failure to make the home.
//
// The check comes first, then gogol's own files are written again: its
// settings, the markers and, where the program needs it, the link to the
// operator's keychain. The previous attempt of the role may have changed
// any of them; nothing else from the operator is linked or copied.
func prepareHome(p *runner.Profile, home string) (refusal string, err error) {
	l := p.OwnHome
	if home == "" {
		return "", errors.New("no home directory for the attempt")
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", fmt.Errorf("make home: %w", err)
	}
	if st, err := os.Lstat(home); err != nil || !st.IsDir() {
		return fmt.Sprintf("%s is not a directory", home), nil
	}
	operator, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("operator's home: %w", err)
	}
	links := slices.Contains(l.LinkSystems, runtime.GOOS)
	refuse := ""
	walkErr := filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(home, path)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		why := homeEntry(l, rel, d, path, operator, links)
		if why == "" {
			return nil
		}
		refuse = fmt.Sprintf("%s %s", path, why)
		return fs.SkipAll
	})
	if walkErr != nil {
		return "", fmt.Errorf("check home: %w", walkErr)
	}
	if refuse != "" {
		return fmt.Sprintf("the %s home of this task's role %s; the attempt was not started (remove it, or start a new run)", p.Display, refuse), nil
	}

	write := func(rel, body string) error {
		path := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return os.WriteFile(path, []byte(body), 0o600)
	}
	for _, m := range l.Markers {
		if err := write(m, ""); err != nil {
			return "", fmt.Errorf("write home: %w", err)
		}
	}
	if l.Settings != "" {
		if err := write(l.Settings, l.SettingsJSON+"\n"); err != nil {
			return "", fmt.Errorf("write home: %w", err)
		}
	}
	if links {
		for _, rel := range l.Links {
			path := filepath.Join(home, filepath.FromSlash(rel))
			if _, err := os.Lstat(path); err == nil {
				continue // checked above: the link to the operator's
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return "", fmt.Errorf("write home: %w", err)
			}
			if err := os.Symlink(filepath.Join(operator, filepath.FromSlash(rel)), path); err != nil {
				return "", fmt.Errorf("write home: %w", err)
			}
		}
	}
	return "", nil
}

// homeEntry says why the home's entry at rel may not be there, or "".
func homeEntry(l *runner.HomeLayout, rel string, d fs.DirEntry, path, operator string, links bool) string {
	if slices.Contains(l.EmptyFiles, rel) {
		// Written by the program itself, empty; anything in it, or any
		// other kind of file, is refused as a refused name is.
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() && info.Size() == 0 {
			return ""
		}
		if slices.Contains(l.RefusedNames, d.Name()) {
			return "is not empty, and would make the program run the commands it names"
		}
		return "is not an empty file"
	}
	if slices.Contains(l.RefusedNames, d.Name()) {
		return "would make the program run the commands it names"
	}
	symlink := d.Type()&fs.ModeSymlink != 0
	switch {
	case slices.Contains(l.Links, rel):
		target, err := os.Readlink(path)
		if !links || !symlink || err != nil || target != filepath.Join(operator, filepath.FromSlash(rel)) {
			return "is not the link to the operator's " + rel + " that gogol makes"
		}
		return ""
	case slices.Contains(l.Dirs, rel):
		if symlink || !d.IsDir() {
			return "is not a directory"
		}
		return ""
	case slices.Contains(l.Markers, rel) || rel == l.Settings || slices.Contains(l.Files, rel):
		if tree, ok := l.FileLinks[rel]; ok && symlink {
			if target, err := os.Readlink(path); err != nil || !linkInto(rel, target, tree) {
				return "is a symbolic link that does not point into " + tree
			}
			return ""
		}
		if !d.Type().IsRegular() {
			return "is not a regular file"
		}
		return ""
	}
	for _, tree := range l.Trees {
		if rel == tree || strings.HasPrefix(rel, tree+"/") {
			if symlink {
				return "is a symbolic link"
			}
			if rel == tree && !d.IsDir() {
				return "is not a directory"
			}
			return ""
		}
	}
	return "is neither one of gogol's files nor a path the program was recorded writing"
}

// linkInto reports whether target, the target of the link at rel, names a
// path below tree: relative, with no ".." element, and inside it.
func linkInto(rel, target, tree string) bool {
	if target == "" || filepath.IsAbs(target) || slices.Contains(strings.Split(filepath.ToSlash(target), "/"), "..") {
		return false
	}
	p := path.Join(path.Dir(rel), filepath.ToSlash(target))
	return strings.HasPrefix(p, tree+"/")
}
