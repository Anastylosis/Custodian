package identify

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func plansOf(rep Report) map[string]string {
	out := map[string]string{}
	for _, r := range rep.URLResults {
		if r.Plan != "" {
			out[r.SceneID] = r.Plan
		}
	}
	for _, r := range rep.Screened {
		if r.Selected {
			out[r.SceneID] = r.Plan
		}
	}
	return out
}

func (f *fakeStash) sent(op string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c.Op == op {
			n++
		}
	}
	return n
}

func TestIdentifyByURLDoesWhatWasApproved(t *testing.T) {
	scenes := []stash.Scene{
		urlScene("1", "https://shop.example/1", "", ""), urlScene("2", "https://shop.example/2", "", ""),
		urlScene("3", "https://shop.example/3", "", ""), urlScene("4", "https://shop.example/4", "", ""),
	}
	f, c := newFakeStash(t, scenes...)
	for _, n := range []string{"1", "2", "3", "4"} {
		f.urlAnswers["https://shop.example/"+n] = &stash.ScrapedScene{Title: "Market Day " + n, RemoteSiteID: "r" + n}
	}
	l := newLedger(t)
	seedScenes(t, l, scenes...)
	opts := Options{Via: "url", Endpoint: "https://box.example", PollInterval: time.Millisecond}
	dry, err := Identify(context.Background(), c, l, opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.Approved = plansOf(dry)
	if len(opts.Approved) != 4 {
		t.Fatalf("plans %v", opts.Approved)
	}
	delete(opts.Approved, "4")

	// 2 says something else now, and 3 was linked in the meantime.
	f.mu.Lock()
	f.urlAnswers["https://shop.example/2"] = &stash.ScrapedScene{Title: "Night Market", RemoteSiteID: "r2"}
	linked := f.scenes["3"]
	linked.StashIDs = []stash.StashID{{Endpoint: "https://box.example", ID: "r3"}}
	f.scenes["3"] = linked
	f.mu.Unlock()

	opts.Commit = true
	rep, err := Identify(context.Background(), c, l, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.URLResults) != 3 || rep.URLResults[0].Err != "" || rep.URLResults[1].Err != ChangedReason || !strings.Contains(rep.URLResults[2].Err, "stash_id") {
		t.Errorf("%s", rep)
	}
	if f.sent("sceneUpdate") != 1 || rep.SelectedCount != 1 {
		t.Errorf("%d updates, %d identified", f.sent("sceneUpdate"), rep.SelectedCount)
	}
	for _, id := range []string{"2", "3", "4"} {
		if f.scenes[id].Title != "" {
			t.Errorf("scene %s was written", id)
		}
	}
	log, err := l.Mutations(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(log, func(m ledger.Mutation) bool { return m.Kind == "identify:update" }); i < 0 || log[i].To != `{"title":"Market Day 1"}` {
		t.Errorf("the log does not say what was written: %+v", log)
	}
}

func TestIdentifyByStashBoxDoesWhatWasApproved(t *testing.T) {
	scenes := []stash.Scene{urlScene("1", "", "", ""), urlScene("2", "", "", ""), urlScene("3", "", "", "")}
	for i := range scenes {
		scenes[i].Files[0].Duration = 600
	}
	f, c := newFakeStash(t, scenes...)
	title := "Market Day"
	f.multiAnswers = func(ids []string) [][]stash.ScrapedScene {
		var out [][]stash.ScrapedScene
		for _, id := range ids {
			name := title
			if id != "1" {
				name = "Pier"
			}
			out = append(out, []stash.ScrapedScene{{Title: name, RemoteSiteID: "r" + id, Duration: 600}})
		}
		return out
	}
	l := newLedger(t)
	seedScenes(t, l, scenes...)
	opts := Options{Via: "stash-box", Endpoint: "https://box.example", Delay: -1, PollInterval: time.Millisecond}
	dry, err := Identify(context.Background(), c, l, opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.Approved = plansOf(dry)
	delete(opts.Approved, "3")
	title = "Night Market"
	opts.Commit = true
	rep, err := Identify(context.Background(), c, l, opts)
	if err != nil || rep.SelectedCount != 1 || rep.Screened[0].Reason != ChangedReason {
		t.Fatalf("%v\n%s", err, rep)
	}
	for _, call := range f.calls {
		if call.Op == "metadataIdentify" {
			input, _ := call.Input["input"].(map[string]any)
			if ids := toStrings(input["sceneIDs"]); !slices.Equal(ids, []string{"2"}) {
				t.Errorf("identified %v", ids)
			}
		}
	}
}

// Stopped in the middle, the run is closed, what was written is reported, and
// nothing more is sent.
func TestIdentifyStopped(t *testing.T) {
	scenes := []stash.Scene{urlScene("1", "https://shop.example/1", "", ""), urlScene("2", "https://shop.example/2", "", "")}
	f, c := newFakeStash(t, scenes...)
	for _, n := range []string{"1", "2"} {
		f.urlAnswers["https://shop.example/"+n] = &stash.ScrapedScene{Title: "Market Day", RemoteSiteID: "r"}
	}
	l := newLedger(t)
	seedScenes(t, l, scenes...)
	ctx, cancel := context.WithCancel(context.Background())
	rep, err := Identify(ctx, c, l, Options{Via: "url", Commit: true, Progress: func(int, int) { cancel() }})
	if !errors.Is(err, context.Canceled) || len(rep.URLResults) != 1 || len(rep.URLResults[0].Wrote) != 1 {
		t.Fatalf("%v\n%s", err, rep)
	}
	if f.sent("sceneUpdate") != 1 || f.sent("metadataIdentify") != 0 {
		t.Error("it went on after the stop")
	}
	var open int
	if err := l.DB().QueryRow(`SELECT COUNT(*) FROM run WHERE finished_at IS NULL OR finished_at = ''`).Scan(&open); err != nil || open != 0 {
		t.Errorf("%d runs left open (%v)", open, err)
	}

	// Waiting for the server's own job is given up, and the answer says so.
	f.jobStatuses = []stash.JobStatus{stash.JobRunning}
	ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	rep, err = Identify(ctx, c, l, Options{Via: "url", Endpoint: "https://box.example", Commit: true, PollInterval: 10 * time.Millisecond})
	if err == nil || rep.JobID == "" || !strings.Contains(rep.JobErr, "goes on in the server") {
		t.Errorf("%v\n%s", err, rep)
	}
}

func TestIdentifySkipGoesOnAfterTheFirst(t *testing.T) {
	var scenes []stash.Scene
	for _, n := range []string{"1", "2", "3"} {
		scenes = append(scenes, urlScene(n, "https://shop.example/"+n, "", ""))
	}
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedScenes(t, l, scenes...)
	var seen []string
	for skip := range 5 {
		rep, err := Identify(context.Background(), c, l, Options{Via: "url", Limit: 1, Skip: skip})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rep.URLResults {
			seen = append(seen, r.SceneID)
		}
	}
	slices.Sort(seen)
	if !slices.Equal(seen, []string{"1", "2", "3"}) {
		t.Errorf("%v", seen)
	}
}
