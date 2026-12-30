package main

// Manual eval: runs the real LLM extraction over a saved profile so we can judge
// quality without re-hitting Apify. Opt-in (needs the `claude` CLI + a file):
//   IG_EVAL_FILE=/tmp/ig.json go test ./cmd/server -run TestEvalReal -v
import (
	"encoding/json"
	"os"
	"testing"
)

func TestEvalReal(t *testing.T) {
	path := os.Getenv("IG_EVAL_FILE")
	if path == "" {
		t.Skip("set IG_EVAL_FILE to a saved Apify profile dump to run")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var profiles []Profile
	if err := json.Unmarshal(data, &profiles); err != nil {
		t.Fatal(err)
	}
	for i := range profiles {
		p := &profiles[i]
		evs := extractEvents(p)
		t.Logf("@%s: %d posts -> %d events", p.Username, len(p.Posts), len(evs))
		for _, e := range evs {
			out, _ := json.MarshalIndent(e, "", "  ")
			t.Logf("%s", out)
		}
	}
}
