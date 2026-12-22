//go:build unix

package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/gogol-ai/gogol/internal/procrun"
	"github.com/gogol-ai/gogol/internal/runner"
)

// binaryID identifies the file that will run: its resolved path, device,
// inode, size and modification time. A file replaced or rewritten under
// the same name has another identity.
type binaryID struct {
	path      string
	dev, ino  uint64
	size      int64
	mtimeNsec int64
}

func (b binaryID) key() string {
	return fmt.Sprintf("%s\x00%d\x00%d\x00%d\x00%d", b.path, b.dev, b.ino, b.size, b.mtimeNsec)
}

// identifyBinary finds the binary that program, as found in the attempt's
// environment, would run: the program itself when it is a native
// executable, or the binary named by the one wrapper form p accepts. A
// non-empty refusal says why gogol cannot tell what would run.
func identifyBinary(p *runner.Profile, program, dir string, env []string) (id binaryID, refusal string, err error) {
	found, err := procrun.LookPath(program, dir, env)
	if err != nil {
		return binaryID{}, "", err
	}
	path, err := filepath.EvalSymlinks(found)
	if err != nil {
		return binaryID{}, "", err
	}
	head, err := readHead(path, 4096)
	if err != nil {
		return binaryID{}, "", err
	}
	if !native(head) {
		if p.Wrapper == nil || !bytes.HasPrefix(head, []byte("#!")) {
			return binaryID{}, fmt.Sprintf("%s is not a native executable, so gogol cannot tell which binary it runs", path), nil
		}
		target, why := wrapperTarget(p.Wrapper, head)
		if why != "" {
			return binaryID{}, fmt.Sprintf("%s is a script that is not the recorded %s wrapper (%s), so gogol cannot tell which binary it runs", path, p.Display, why), nil
		}
		if path, err = filepath.EvalSymlinks(target); err != nil {
			return binaryID{}, "", fmt.Errorf("the wrapper's binary: %w", err)
		}
		if head, err = readHead(path, 4096); err != nil {
			return binaryID{}, "", err
		}
		if !native(head) {
			return binaryID{}, fmt.Sprintf("%s, named by the wrapper, is not a native executable, so gogol cannot tell which binary it runs", path), nil
		}
	}
	id, err = statID(path)
	return id, "", err
}

func statID(path string) (binaryID, error) {
	st, err := os.Stat(path)
	if err != nil {
		return binaryID{}, err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return binaryID{}, fmt.Errorf("%s: no device and inode", path)
	}
	return binaryID{path: path, dev: uint64(sys.Dev), ino: uint64(sys.Ino), size: st.Size(), mtimeNsec: st.ModTime().UnixNano()}, nil
}

func readHead(path string, n int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	k, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, err
	}
	return buf[:k], nil
}

// native reports whether head starts a Mach-O (thin or universal) or ELF
// executable.
func native(head []byte) bool {
	if len(head) < 4 {
		return false
	}
	for _, magic := range [][]byte{
		{0x7f, 'E', 'L', 'F'},
		{0xfe, 0xed, 0xfa, 0xce}, {0xce, 0xfa, 0xed, 0xfe}, // Mach-O 32-bit
		{0xfe, 0xed, 0xfa, 0xcf}, {0xcf, 0xfa, 0xed, 0xfe}, // Mach-O 64-bit
		{0xca, 0xfe, 0xba, 0xbe}, // universal
	} {
		if bytes.HasPrefix(head, magic) {
			return true
		}
	}
	return false
}

// wrapperExec is the command line of the wrapper form: an optional
// variable set to true, then exec of an absolute path, quoted or not, with
// "$@".
var wrapperExec = regexp.MustCompile(`^(?:([A-Z_]+)=(?:"true"|true)[ \t]+)?exec[ \t]+(?:"(/[^"$\x60\\]*)"|(/[^\s"'$\x60\\;&|<>()]*))[ \t]+"\$@"$`)

// wrapperTarget returns the absolute path the script whose whole text is
// script runs, or why it is not the form w.
func wrapperTarget(w *runner.WrapperForm, script []byte) (string, string) {
	if len(script) >= 4096 {
		return "", "it is too long"
	}
	lines := strings.Split(strings.TrimSuffix(string(script), "\n"), "\n")
	if len(lines) != 2 || lines[0] != w.Interpreter {
		return "", fmt.Sprintf("it must be %q and one exec line", w.Interpreter)
	}
	m := wrapperExec.FindStringSubmatch(lines[1])
	if m == nil {
		return "", "its command is not one exec of an absolute path with \"$@\""
	}
	if m[1] != "" && m[1] != w.Env {
		return "", fmt.Sprintf("it sets %s", m[1])
	}
	target := m[2] + m[3]
	if filepath.Base(target) != w.Target {
		return "", fmt.Sprintf("it runs %s, not a file named %s", target, w.Target)
	}
	return target, ""
}

// checkVersion reads the version of binary id, once per identity per run,
// and says why the attempt may not start unless it is one p was recorded
// with.
func (e *Executor) checkVersion(ctx context.Context, p *runner.Profile, id binaryID, runID, dir string, env []string) (string, error) {
	key := runID + "\x00" + id.key()
	version, cached := e.versions.Load(key)
	if !cached {
		res, err := procrun.Capture(ctx, procrun.Captured{
			Path: id.path, Args: []string{id.path, p.VersionFlag}, Dir: dir, Env: env,
			Timeout: 30 * time.Second, MaxStdout: 4096, StderrTail: 1024, KillGrace: time.Second,
		})
		if err != nil {
			return "", fmt.Errorf("read the version of %s: %w", id.path, err)
		}
		if res.ExitCode != 0 || res.TimedOut || res.Overflow {
			return fmt.Sprintf("%s %s did not report a version (exit %d%s)", id.path, p.VersionFlag, res.ExitCode, tail(res.Stderr)), nil
		}
		line, _, _ := strings.Cut(strings.TrimSpace(string(res.Stdout)), "\n")
		version, _ = e.versions.LoadOrStore(key, strings.TrimSpace(line))
	}
	if v := version.(string); !slices.Contains(p.Versions, v) {
		return fmt.Sprintf("%s reports version %q, which gogol has not recorded (recorded: %s): its guarantees come from experiments with those versions; install one of them",
			id.path, v, strings.Join(p.Versions, ", ")), nil
	}
	return "", nil
}

func tail(stderr []byte) string {
	if s := strings.TrimSpace(string(stderr)); s != "" {
		return ": " + s
	}
	return ""
}
