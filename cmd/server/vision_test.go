package main

// Manual OCR eval: runs the real vision pass over a saved "posts" dump (flat []Post)
// so we can confirm flyer extraction without re-hitting Apify. Opt-in (needs `claude`
// + image download + a file):
//   IG_VISION_FILE=/tmp/astorialive_posts.json OCR_MAX_POSTS=1 go test ./cmd/server -run TestVisionReal -v -timeout 400s
import (
	"encoding/json"
	"os"
	"testing"
)

func TestVisionReal(t *testing.T) {
	path := os.Getenv("IG_VISION_FILE")
	if path == "" {
		t.Skip("set IG_VISION_FILE to a saved Apify posts dump ([]Post) to run")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var posts []Post
	if err := json.Unmarshal(data, &posts); err != nil {
		t.Fatal(err)
	}
	extractStore = map[string][]llmEvent{}
	usedHashes = map[string]bool{}
	user := "astorialive"
	if len(posts) > 0 && posts[0].OwnerUsername != "" {
		user = posts[0].OwnerUsername
	}
	p := &Profile{Username: user, Posts: posts}
	evs := visionExtractEvents(p, nil)
	t.Logf("@%s: %d posts -> %d vision events", p.Username, len(p.Posts), len(evs))
	for _, e := range evs {
		out, _ := json.MarshalIndent(e, "", "  ")
		t.Logf("%s", out)
	}
}
