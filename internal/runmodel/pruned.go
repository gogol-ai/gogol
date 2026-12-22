package runmodel

import (
	"encoding/json"
	"fmt"
	"time"
)

// EventPruned is the journal event of a prune: appended to a
// finished run before its guard copies are removed, listing what is
// removed. A run with one is never resumed (D6).
const EventPruned = "run.pruned"

// Pruned is one run.pruned event: the copies directories it lists (paths
// relative to the run directory, "guard/<task>.<n>/files"), their file
// count and bytes measured before removal, the run's status then, whether
// --include-failed was given and the gogol version that pruned.
type Pruned struct {
	Dirs          []string
	Files         int
	Bytes         int64
	Status        string
	IncludeFailed bool
	Version       string
	// Links is the number of review and rollback diff links to removed
	// copies that the prune removes (0: none, or recorded before links
	// were removed).
	Links int
	At    time.Time
	// Hash is the event's chain hash.
	Hash string
}

// Detail is the event payload of p, as AppendRunEvent takes it.
func (p Pruned) Detail() map[string]any {
	dirs := p.Dirs
	if dirs == nil {
		dirs = []string{}
	}
	d := map[string]any{"dirs": dirs, "files": p.Files, "bytes": p.Bytes, "status": p.Status,
		"include_failed": p.IncludeFailed, "version": p.Version}
	if p.Links > 0 {
		d["links"] = p.Links
	}
	return d
}

// ParsePruned reads a run.pruned event.
func ParsePruned(ev EventRecord) (Pruned, error) {
	if ev.Type != EventPruned {
		return Pruned{}, fmt.Errorf("event %d is %s, not %s", ev.Seq, ev.Type, EventPruned)
	}
	var p struct {
		Dirs          []string `json:"dirs"`
		Files         int      `json:"files"`
		Bytes         int64    `json:"bytes"`
		Status        string   `json:"status"`
		IncludeFailed bool     `json:"include_failed"`
		Version       string   `json:"version"`
		Links         int      `json:"links"`
	}
	if err := json.Unmarshal([]byte(ev.Payload), &p); err != nil {
		return Pruned{}, err
	}
	return Pruned{Dirs: p.Dirs, Files: p.Files, Bytes: p.Bytes, Status: p.Status, IncludeFailed: p.IncludeFailed,
		Version: p.Version, Links: p.Links, At: ev.At, Hash: ev.Hash}, nil
}
