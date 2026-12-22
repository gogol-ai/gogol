package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gogol-ai/gogol/internal/group"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Groups of runs. Every change of a group's state is written with
// the event that describes it in one transaction (GroupTx), and the events
// are chained like a run's, keyed by the group id.

// GroupTx is one transaction on a group: state changes and their events.
type GroupTx struct {
	ctx   context.Context
	tx    *sql.Tx
	group string
	at    time.Time
}

// GroupTx runs fn in one write transaction on the group id. Events appended
// in it are stamped at.
func (s *Store) GroupTx(ctx context.Context, id string, at time.Time, fn func(tx *GroupTx) error) error {
	return s.inTx(ctx, func(tx *sql.Tx) error { return fn(&GroupTx{ctx: ctx, tx: tx, group: id, at: at}) })
}

// CreateGroup stores a new group with its frozen file and members, and its
// first event.
func (s *Store) CreateGroup(ctx context.Context, g group.Group) error {
	return s.GroupTx(ctx, g.ID, g.CreatedAt, func(tx *GroupTx) error {
		if _, err := tx.tx.ExecContext(ctx,
			`INSERT INTO groups(id, name, file_path, file_text, file_sha256, status, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			g.ID, g.Name, g.FilePath, g.FileText, g.FileSHA256, g.Status, ts(g.CreatedAt)); err != nil {
			return err
		}
		for i, m := range g.Members {
			deps, err := json.Marshal(nonNil(m.DependsOn))
			if err != nil {
				return err
			}
			if _, err := tx.tx.ExecContext(ctx,
				`INSERT INTO group_members(group_id, position, member_id, dir, workflow, depends_on) VALUES (?, ?, ?, ?, ?, ?)`,
				g.ID, i, m.ID, m.Dir, m.Workflow, string(deps)); err != nil {
				return err
			}
		}
		return tx.Event(group.EventCreated, "", group.CreatedDetail(g))
	})
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Event appends an event to the group's journal, chained to its last one.
func (t *GroupTx) Event(typ, member string, payload map[string]any) error {
	if payload == nil {
		payload = map[string]any{}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode event payload: %w", err)
	}
	prev := journal.Genesis(t.group)
	var last sql.NullString
	err = t.tx.QueryRowContext(t.ctx, `SELECT hash FROM group_events WHERE group_id = ? ORDER BY seq DESC LIMIT 1`, t.group).Scan(&last)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	default:
		h, ok := journal.ParseHex(last.String)
		if !ok {
			return fmt.Errorf("journal of group %s: its last event has a malformed hash; check it with gogol group journal %s", t.group, t.group)
		}
		prev = h
	}
	e := journal.Entry{RunID: t.group, Type: typ, Payload: data, At: ts(t.at)}
	var task any
	if member != "" {
		task, e.TaskID = member, &member
	}
	prevHex := journal.Hex(prev)
	if err := t.tx.QueryRowContext(t.ctx,
		`INSERT INTO group_events(group_id, member_id, type, payload, at, prev_hash, hash) VALUES (?, ?, ?, ?, ?, ?, '') RETURNING seq`,
		t.group, task, typ, string(data), e.At, prevHex).Scan(&e.Seq); err != nil {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx, `UPDATE group_events SET hash = ? WHERE seq = ?`, journal.Hex(journal.Hash(e, prev)), e.Seq)
	return err
}

// SetStatus sets the group's status.
func (t *GroupTx) SetStatus(status string) error {
	_, err := t.tx.ExecContext(t.ctx, `UPDATE groups SET status = ? WHERE id = ?`, status, t.group)
	return err
}

// SetLanding sets the state of the group's landing.
func (t *GroupTx) SetLanding(state string) error {
	_, err := t.tx.ExecContext(t.ctx, `UPDATE groups SET landing = ? WHERE id = ?`, state, t.group)
	return err
}

// StartOperation records an operation before its child starts and returns
// its id.
func (t *GroupTx) StartOperation(o group.Operation) (int64, error) {
	deps, err := json.Marshal(o.Deps)
	if err != nil {
		return 0, err
	}
	if o.Deps == nil {
		deps = []byte("[]")
	}
	err = t.tx.QueryRowContext(t.ctx,
		`INSERT INTO group_operations(group_id, member_id, kind, number, check_only, run_id, lock_file, workflow_sha256, deps, replaces, started_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		t.group, o.Member, o.Kind, o.Number, o.Check, o.RunID, o.LockFile, o.WorkflowSHA256, string(deps), o.Replaces, ts(t.at)).Scan(&o.ID)
	if err != nil {
		return 0, err
	}
	if err := t.Event(group.EventOperationStarted, o.Member, group.OperationStartedDetail(o)); err != nil {
		return 0, err
	}
	if o.Replaces != "" {
		if err := t.Event(group.EventRunReplaced, o.Member, group.RunReplacedDetail(o)); err != nil {
			return 0, err
		}
	}
	return o.ID, nil
}

// EndOperation records the end of an operation: its outcome, the receipt
// its child left, and for a failed launch the exit code and what was left.
func (t *GroupTx) EndOperation(o group.Operation) error {
	var code any
	if o.ExitCode != nil {
		code = *o.ExitCode
	}
	res, err := t.tx.ExecContext(t.ctx,
		`UPDATE group_operations SET outcome = ?, exit_code = ?, leftover = ?, receipt_begin = ?, receipt_end = ?, ended_at = ?
		 WHERE id = ? AND group_id = ? AND outcome = ''`,
		o.Outcome, code, o.Leftover, o.ReceiptBegin, o.ReceiptEnd, ts(t.at), o.ID, t.group)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("operation %d of group %s is not open", o.ID, t.group)
	}
	return t.Event(group.OperationEndedEvent(o), o.Member, group.OperationEndedDetail(o))
}

// AddResult records a result of a member's run.
func (t *GroupTx) AddResult(r group.Result) error {
	marks, err := json.Marshal(r.Marks)
	if err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(t.ctx,
		`INSERT INTO group_results(group_id, member_id, run_id, status, journal_head, branch_tip, tree_sha256, dir, reconciled, marks, recorded_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.group, r.Member, r.RunID, r.Status, r.JournalHead, r.BranchTip, r.Tree, r.Dir, r.Reconciled, string(marks), ts(t.at)); err != nil {
		return err
	}
	return t.Event(group.ResultEvent(r), r.Member, group.ResultDetail(r))
}

// AddIntent records a landing intent and returns its id.
func (t *GroupTx) AddIntent(in group.Intent) (int64, error) {
	if err := t.tx.QueryRowContext(t.ctx,
		`INSERT INTO group_intents(group_id, mode, no_sandbox, state, created_at) VALUES (?, ?, ?, ?, ?) RETURNING id`,
		t.group, in.Mode, in.NoSandbox, group.IntentOpen, ts(t.at)).Scan(&in.ID); err != nil {
		return 0, err
	}
	for i, m := range in.Members {
		if _, err := t.tx.ExecContext(t.ctx,
			`INSERT INTO group_intent_members(intent_id, position, member_id, run_id, branch, expected_head) VALUES (?, ?, ?, ?, ?, ?)`,
			in.ID, i, m.Member, m.RunID, m.Branch, m.ExpectedHead); err != nil {
			return 0, err
		}
	}
	return in.ID, t.Event(group.EventLandingIntended, "", group.IntentDetail(in))
}

// SetIntentState closes an intent (abandoned or closed) with the event typ.
func (t *GroupTx) SetIntentState(intent int64, state, typ string, payload map[string]any) error {
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE group_intents SET state = ? WHERE id = ? AND group_id = ?`, state, intent, t.group); err != nil {
		return err
	}
	return t.Event(typ, "", group.IntentClosedDetail(intent, payload))
}

// SetExpectedHead records a new expected HEAD of a member of an intent.
func (t *GroupTx) SetExpectedHead(intent int64, member, head string) error {
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE group_intent_members SET expected_head = ? WHERE intent_id = ? AND member_id = ?`, head, intent, member); err != nil {
		return err
	}
	return t.Event(group.EventLandingExpectedHead, member, group.ExpectedHeadDetail(intent, head))
}

// LandingStarted records that a member's landing of an intent starts.
func (t *GroupTx) LandingStarted(intent int64, member string, operation int64) error {
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE group_intent_members SET started = 1, ended = '' WHERE intent_id = ? AND member_id = ?`, intent, member); err != nil {
		return err
	}
	return t.Event(group.EventMemberLandingStarted, member, group.LandingStartedDetail(intent, operation))
}

// LandingEnded records how a member's started landing ended.
func (t *GroupTx) LandingEnded(intent int64, member, ended string) error {
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE group_intent_members SET ended = ? WHERE intent_id = ? AND member_id = ?`, ended, intent, member); err != nil {
		return err
	}
	return t.Event(group.EventMemberLandingEnded, member, group.LandingEndedDetail(intent, ended))
}

// PutLanding records a member's landing as its own journal shows it.
func (t *GroupTx) PutLanding(l group.Landing) error {
	overrides, err := json.Marshal(nonNil(l.Overrides))
	if err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(t.ctx,
		`INSERT INTO group_landings(group_id, member_id, run_id, branch, head_before, commit_sha, mode, gate, no_sandbox, overrides, contained,
		   journal_head, intent_id, conforms, why, recorded_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.group, l.Member, l.RunID, l.Branch, l.HeadBefore, l.Commit, l.Mode, l.Gate, l.NoSandbox, string(overrides), l.Contained,
		l.JournalHead, l.IntentID, l.Conforms, l.Why, ts(t.at)); err != nil {
		return err
	}
	return t.Event(group.EventMemberLanded, l.Member, group.LandingDetail(l))
}

// GetGroup reads a group whole; runmodel.ErrNotFound for an unknown id. In a
// ReadSnapshot, it and the other group reads see the snapshot's state.
func (s *Store) GetGroup(ctx context.Context, id string) (*group.Group, error) {
	g := &group.Group{ID: id}
	var created string
	err := s.runQueries.db.QueryRowContext(ctx, `SELECT name, file_path, file_text, file_sha256, status, landing, created_at FROM groups WHERE id = ?`, id).
		Scan(&g.Name, &g.FilePath, &g.FileText, &g.FileSHA256, &g.Status, &g.Landing, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("group %q: %w", id, runmodel.ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	if g.CreatedAt, err = parseTS(created); err != nil {
		return nil, err
	}
	if err := s.each(ctx, `SELECT member_id, dir, workflow, depends_on FROM group_members WHERE group_id = ? ORDER BY position`, id, func(r *sql.Rows) error {
		var m group.Member
		var deps string
		if err := r.Scan(&m.ID, &m.Dir, &m.Workflow, &deps); err != nil {
			return err
		}
		g.Members = append(g.Members, m)
		return json.Unmarshal([]byte(deps), &g.Members[len(g.Members)-1].DependsOn)
	}); err != nil {
		return nil, err
	}
	if err := s.each(ctx, `SELECT id, member_id, kind, number, check_only, run_id, lock_file, workflow_sha256, deps, receipt_begin, receipt_end,
		outcome, exit_code, leftover, replaces, started_at, ended_at FROM group_operations WHERE group_id = ? ORDER BY id`, id, func(r *sql.Rows) error {
		var o group.Operation
		var deps, started string
		var code sql.NullInt64
		var ended sql.NullString
		if err := r.Scan(&o.ID, &o.Member, &o.Kind, &o.Number, &o.Check, &o.RunID, &o.LockFile, &o.WorkflowSHA256, &deps, &o.ReceiptBegin, &o.ReceiptEnd,
			&o.Outcome, &code, &o.Leftover, &o.Replaces, &started, &ended); err != nil {
			return err
		}
		if code.Valid {
			c := int(code.Int64)
			o.ExitCode = &c
		}
		var err error
		if o.StartedAt, err = parseTS(started); err != nil {
			return err
		}
		if ended.Valid {
			if o.EndedAt, err = parseTS(ended.String); err != nil {
				return err
			}
		}
		if err := json.Unmarshal([]byte(deps), &o.Deps); err != nil {
			return err
		}
		g.Operations = append(g.Operations, o)
		return nil
	}); err != nil {
		return nil, err
	}
	if err := s.each(ctx, `SELECT id, member_id, run_id, status, journal_head, branch_tip, tree_sha256, dir, reconciled, marks, recorded_at
		FROM group_results WHERE group_id = ? ORDER BY id`, id, func(r *sql.Rows) error {
		var res group.Result
		var marks, at string
		if err := r.Scan(&res.ID, &res.Member, &res.RunID, &res.Status, &res.JournalHead, &res.BranchTip, &res.Tree, &res.Dir, &res.Reconciled, &marks, &at); err != nil {
			return err
		}
		var err error
		if res.At, err = parseTS(at); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(marks), &res.Marks); err != nil {
			return err
		}
		g.Results = append(g.Results, res)
		return nil
	}); err != nil {
		return nil, err
	}
	if err := s.each(ctx, `SELECT id, mode, no_sandbox, state, created_at FROM group_intents WHERE group_id = ? ORDER BY id`, id, func(r *sql.Rows) error {
		var in group.Intent
		var at string
		if err := r.Scan(&in.ID, &in.Mode, &in.NoSandbox, &in.State, &at); err != nil {
			return err
		}
		var err error
		in.At, err = parseTS(at)
		g.Intents = append(g.Intents, in)
		return err
	}); err != nil {
		return nil, err
	}
	for i := range g.Intents {
		in := &g.Intents[i]
		if err := s.each(ctx, `SELECT member_id, run_id, branch, expected_head, started, ended FROM group_intent_members WHERE intent_id = ? ORDER BY position`, in.ID, func(r *sql.Rows) error {
			var m group.IntentMember
			if err := r.Scan(&m.Member, &m.RunID, &m.Branch, &m.ExpectedHead, &m.Started, &m.Ended); err != nil {
				return err
			}
			in.Members = append(in.Members, m)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	if err := s.each(ctx, `SELECT member_id, run_id, branch, head_before, commit_sha, mode, gate, no_sandbox, overrides, contained, journal_head,
		intent_id, conforms, why, recorded_at FROM group_landings WHERE group_id = ? ORDER BY recorded_at, rowid`, id, func(r *sql.Rows) error {
		var l group.Landing
		var overrides, at string
		if err := r.Scan(&l.Member, &l.RunID, &l.Branch, &l.HeadBefore, &l.Commit, &l.Mode, &l.Gate, &l.NoSandbox, &overrides, &l.Contained, &l.JournalHead,
			&l.IntentID, &l.Conforms, &l.Why, &at); err != nil {
			return err
		}
		var err error
		if l.At, err = parseTS(at); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(overrides), &l.Overrides); err != nil {
			return err
		}
		if len(l.Overrides) == 0 {
			l.Overrides = nil
		}
		g.Landings = append(g.Landings, l)
		return nil
	}); err != nil {
		return nil, err
	}
	return g, nil
}

// each runs a query with one argument and calls fn for every row, on the
// snapshot's connection in a ReadSnapshot.
func (s *Store) each(ctx context.Context, query string, arg any, fn func(*sql.Rows) error) error {
	rows, err := s.runQueries.db.QueryContext(ctx, query, arg)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// GroupSummary is a group as a list shows it (group.Summary).
type GroupSummary = group.Summary

// ListGroups returns the groups of this state directory, newest first.
func (s *Store) ListGroups(ctx context.Context) ([]GroupSummary, error) {
	var out []GroupSummary
	err := s.each(ctx, `SELECT g.id, g.name, g.status, g.landing, g.created_at, (SELECT COUNT(*) FROM group_members m WHERE m.group_id = g.id)
		FROM groups g WHERE ?1 = ?1 ORDER BY g.created_at DESC, g.id DESC`, 1, func(r *sql.Rows) error {
		var g GroupSummary
		var at string
		if err := r.Scan(&g.ID, &g.Name, &g.Status, &g.Landing, &at, &g.Members); err != nil {
			return err
		}
		var err error
		g.CreatedAt, err = parseTS(at)
		out = append(out, g)
		return err
	})
	return out, err
}

// GroupChainEntries returns a group's events as stored, in order, for
// verifying its chain. A member id is in TaskID.
func (s *Store) GroupChainEntries(ctx context.Context, id string) ([]journal.Entry, error) {
	var out []journal.Entry
	err := s.each(ctx, `SELECT seq, member_id, type, payload, at, prev_hash, hash FROM group_events WHERE group_id = ? ORDER BY seq`, id, func(r *sql.Rows) error {
		e := journal.Entry{RunID: id}
		var member sql.NullString
		var prev, hash string
		if err := r.Scan(&e.Seq, &member, &e.Type, &e.Payload, &e.At, &prev, &hash); err != nil {
			return err
		}
		if e.Payload == nil {
			e.Payload = []byte{}
		}
		if member.Valid {
			e.TaskID = &member.String
		}
		e.PrevHash, e.Hash = &prev, &hash
		out = append(out, e)
		return nil
	})
	return out, err
}
