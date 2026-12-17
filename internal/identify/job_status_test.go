package identify

import (
	"context"
	"testing"

	stash "github.com/Anastylosis/stash-go"
)

func TestAFailedJobFailsTheCommand(t *testing.T) {
	one := noStashIDScene("1", 1000)
	f, c := newFakeStash(t, one)
	f.multiAnswers = func(ids []string) [][]stash.ScrapedScene {
		return [][]stash.ScrapedScene{{{RemoteSiteID: "sid-1", Duration: 1000}}}
	}
	f.jobStatuses = []stash.JobStatus{stash.JobFailed}
	l := newLedger(t)
	seedScenes(t, l, one)
	rep, err := Identify(context.Background(), c, l, Options{Via: "stash-box", Endpoint: "https://sb.test/graphql", Commit: true, Delay: -1, PollInterval: 1})
	if err == nil && rep.JobErr != "" {
		t.Errorf("job failed (%s) but Identify returned nil: `custodian identify` exits 0", rep.JobErr)
	}
}
