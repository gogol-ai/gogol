package push

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

func TestPushedPayload(t *testing.T) {
	t.Parallel()
	good := `{"destination_id":"` + strings.Repeat("d", 64) + `","destination":"/srv/x.git","remote":"origin","branch":"x","commit":"` +
		strings.Repeat("c", 40) + `","outcome":"created","verified":{"result":"verified","counts":{"reproduced":1},"event":"` + strings.Repeat("e", 64) + `"}}`
	d, err := detailOf([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(d)
	p, err := runmodel.ParsePushed(runmodel.EventRecord{Type: runmodel.EventPushed, Payload: string(b)})
	if err != nil || p.Branch != "x" || p.Remote != "origin" || p.Verified.Event != strings.Repeat("e", 64) || p.Anchor != nil || p.LandCommit != "" {
		t.Errorf("%+v %v", p, err)
	}
	if _, err := detailOf([]byte(strings.Replace(good, `"event":"`+strings.Repeat("e", 64)+`"`, `"event":""`, 1))); err == nil {
		t.Error("a payload without the verification's event was built")
	}
}

// detailOf builds a run.pushed payload from its JSON form.
func detailOf(raw []byte) (map[string]any, error) {
	var p runmodel.PushedPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	return pushedDetail(p)
}
