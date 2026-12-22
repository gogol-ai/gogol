//go:build unix

package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/group"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

func (e *env) groupRun(ctx context.Context, args []string) int {
	c := e.newCommand("group run", true)
	pos, code, ok := e.args(c, args, 1, "group run <group.yaml> [-v]")
	if !ok {
		return code
	}
	f, data, ok := e.loadGroup(pos[0])
	if !ok {
		return ExitUsage
	}
	members := group.Order(f.Members)
	warnings, problems := group.CheckStart(ctx, gitrepo.New(), members)
	e.warn(warnings)
	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintf(e.stderr, "gogol: %s\n", p)
		}
		fmt.Fprintln(e.stderr, "gogol: the group was not started: no group, run or worktree was created")
		return ExitUsage
	}
	s, stateDir, err := openStore(ctx, *c.stateDir, true)
	if err != nil {
		return e.fail("%v", err)
	}
	defer s.Close()
	id := group.IDPrefix + engine.NewRunID(time.Now())
	for {
		if _, err := s.GetGroup(ctx, id); errors.Is(err, runmodel.ErrNotFound) {
			break
		} else if err != nil {
			return e.fail("%v", err)
		}
		id = group.IDPrefix + engine.NewRunID(time.Now())
	}
	release, err := group.Lock(stateDir, id)
	if err != nil {
		return e.fail("%v", err)
	}
	defer release()
	sum := sha256.Sum256(data)
	g := group.Group{ID: id, Name: f.Name, FilePath: f.Path, FileText: string(data), FileSHA256: hex.EncodeToString(sum[:]),
		Status: group.StatusRunning, CreatedAt: time.Now(), Members: members}
	if err := s.CreateGroup(ctx, g); err != nil {
		return e.fail("create the group: %v", err)
	}
	gc := e.newGroupCtx(ctx, s, stateDir, &g, *c.verbose)
	if err := gc.Reload(); err != nil {
		return e.fail("%v", err)
	}
	var ids []string
	for _, m := range members {
		ids = append(ids, m.ID)
	}
	fmt.Fprintf(e.stdout, "Group %s (%s) started (state: %s); order: %s\n", id, f.Name, stateDir, strings.Join(ids, ", "))
	return gc.finish(gc.advance())
}
