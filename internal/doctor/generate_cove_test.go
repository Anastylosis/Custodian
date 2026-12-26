package doctor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Anastylosis/Custodian/internal/coveserver"
	stash "github.com/Anastylosis/stash-go"
)

// The Stash flow on Cove: the phash-less videos go to Cove's generate job,
// custodian waits for it and reads them back.
func TestGeneratePhashesOnCove(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedPhashGap(t, l,
		stash.Scene{ID: "3", Files: []stash.File{fileNoPhash("30", "/media/a.mp4", 1)}},
	)
	var mu sync.Mutex
	var sent []string
	polls, generated := 0, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/metadata/generate":
			sent = append(sent, string(b))
			_, _ = io.WriteString(w, `{"jobId":"g1"}`)
		case "/api/jobs/g1":
			polls++
			status := "running"
			if polls > 1 {
				status, generated = "completed", true
			}
			_, _ = io.WriteString(w, `{"id":"g1","status":"`+status+`","progress":0.5}`)
		case "/api/videos/3":
			fp := `[]`
			if generated {
				fp = `[{"type":"phash","value":"ABCDEF0123456789"}]`
			}
			_, _ = io.WriteString(w, `{"id":3,"primaryFileId":30,"files":[{"id":30,"path":"/media/a.mp4","basename":"a.mp4","duration":1,"fingerprints":`+fp+`}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client := coveserver.New(coveserver.Options{URL: srv.URL, APIToken: "tok"})

	rep, err := GeneratePhashes(ctx, client, l, GenerateOptions{Commit: true, PollInterval: 1})
	if err != nil {
		t.Fatal(err)
	}
	if rep.JobID != "g1" || rep.JobStatus != string(stash.JobFinished) || rep.Resynced != 1 {
		t.Errorf("report = %+v", rep)
	}
	if len(sent) != 1 || !strings.Contains(sent[0], `"videoIds":[3]`) || !strings.Contains(sent[0], `"phashes":true`) || strings.Count(sent[0], "true") != 1 {
		t.Errorf("generate sent %v", sent)
	}
	gap, err := l.PhashGapScenes(ctx)
	if err != nil || len(gap) != 0 {
		t.Errorf("gap after generating: %+v, %v", gap, err)
	}
}
