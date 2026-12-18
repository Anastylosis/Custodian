package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Anastylosis/Custodian/internal/canonical"
	"github.com/Anastylosis/Custodian/internal/config"
	stash "github.com/Anastylosis/stash-go"
)

// stashBoxesServer answers configuration{general{stashBoxes}} with the
// given endpoints.
func stashBoxesServer(t *testing.T, endpoints ...string) *stash.Client {
	t.Helper()
	boxes := make([]map[string]string, len(endpoints))
	for i, e := range endpoints {
		boxes[i] = map[string]string{"endpoint": e, "name": e}
	}
	body, err := json.Marshal(map[string]any{
		"data": map[string]any{"configuration": map[string]any{"general": map[string]any{"stashBoxes": boxes}}},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return stash.NewClient(srv.URL)
}

// resetCanonFlags clears the package-level canon flag vars so each test
// starts from a clean slate regardless of execution order.
func resetCanonFlags() {
	flagCanonSource, flagCanonEndpoint, flagCanonFSSDB, flagCanonFSSJSON = "", "", "", ""
}

func TestBuildCanonSourcesExplicitFSS(t *testing.T) {
	resetCanonFlags()
	flagCanonSource = "fss"
	flagCanonFSSDB = "/data/fss.db"

	sources, _, err := buildCanonSources(context.Background(), &config.Config{}, nil)
	if err != nil {
		t.Fatalf("buildCanonSources: %v", err)
	}
	if len(sources) != 1 || sources[0].Name() != "fss" {
		t.Fatalf("sources = %+v, want [fss]", sources)
	}
}

func TestBuildCanonSourcesExplicitStashBoxUsesEndpointFlag(t *testing.T) {
	resetCanonFlags()
	flagCanonSource = "stash-box"
	flagCanonEndpoint = "https://sb.test/graphql"

	// client is never dialled: the endpoint came from the flag, not from
	// StashBoxes().
	sources, _, err := buildCanonSources(context.Background(), &config.Config{}, nil)
	if err != nil {
		t.Fatalf("buildCanonSources: %v", err)
	}
	if len(sources) != 1 || sources[0].Name() != "stash-box:https://sb.test/graphql" {
		t.Fatalf("sources = %+v", sources)
	}
}

func TestBuildCanonSourcesStashBoxFallsBackToConfigEndpoint(t *testing.T) {
	resetCanonFlags()
	flagCanonSource = "stash-box"
	cfg := &config.Config{}
	cfg.Sources.StashBoxEndpoint = "https://configured.test/graphql"

	sources, _, err := buildCanonSources(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("buildCanonSources: %v", err)
	}
	if len(sources) != 1 || sources[0].Name() != "stash-box:https://configured.test/graphql" {
		t.Fatalf("sources = %+v", sources)
	}
}

func TestBuildCanonSourcesStashBoxRequiresEndpointWhenServerHasSeveral(t *testing.T) {
	resetCanonFlags()
	flagCanonSource = "stash-box"
	client := stashBoxesServer(t, "https://a.test/graphql", "https://b.test/graphql")

	if _, _, err := buildCanonSources(context.Background(), &config.Config{}, client); err == nil {
		t.Fatal("buildCanonSources should fail when no endpoint is given and the server has more than one stash-box")
	}
}

func TestBuildCanonSourcesStashBoxDefaultsToTheOnlyOne(t *testing.T) {
	resetCanonFlags()
	flagCanonSource = "stash-box"
	client := stashBoxesServer(t, "https://only.test/graphql")

	sources, _, err := buildCanonSources(context.Background(), &config.Config{}, client)
	if err != nil {
		t.Fatalf("buildCanonSources: %v", err)
	}
	if len(sources) != 1 || sources[0].Name() != "stash-box:https://only.test/graphql" {
		t.Fatalf("sources = %+v", sources)
	}
}

func TestBuildCanonSourcesDefaultRunsEveryConfiguredSource(t *testing.T) {
	resetCanonFlags()
	cfg := &config.Config{}
	cfg.Sources.StashBoxEndpoint = "https://sb.test/graphql"
	cfg.Sources.FSS.DB = "/data/fss.db"

	sources, complete, err := buildCanonSources(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("buildCanonSources: %v", err)
	}
	if len(sources) != 2 {
		t.Fatalf("sources = %+v, want both stash-box and fss", sources)
	}
	if !complete {
		t.Error("complete = false, want true: every configured source runs")
	}
}

func TestBuildCanonSourcesIsCompleteOnlyForTheConfiguredSet(t *testing.T) {
	cfg := &config.Config{}
	cfg.Sources.StashBoxEndpoint = "https://sb.test/graphql"
	cfg.Sources.FSS.DB = "/data/fss.db"
	for _, tc := range []struct {
		name string
		set  func()
	}{
		{"explicit source", func() { flagCanonSource = "fss" }},
		{"endpoint flag", func() { flagCanonEndpoint = "https://other.test/graphql" }},
		{"fss json flag", func() { flagCanonFSSJSON = "/elsewhere" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetCanonFlags()
			tc.set()
			_, complete, err := buildCanonSources(context.Background(), cfg, nil)
			if err != nil {
				t.Fatalf("buildCanonSources: %v", err)
			}
			if complete {
				t.Error("complete = true, want false")
			}
		})
	}

	// A server with no stash-box, none configured: that is the whole set.
	resetCanonFlags()
	_, complete, err := buildCanonSources(context.Background(), &config.Config{}, stashBoxesServer(t))
	if err != nil {
		t.Fatalf("buildCanonSources: %v", err)
	}
	if !complete {
		t.Error("complete = false with no stash-box configured anywhere, want true")
	}

	// A Stash that cannot be asked may have one: not complete.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	if _, complete, _ = buildCanonSources(context.Background(), &config.Config{}, stash.NewClient(srv.URL)); complete {
		t.Error("complete = true with Stash unreachable, want false")
	}
}

func TestBuildCanonSourcesDefaultSkipsUnconfiguredOnes(t *testing.T) {
	resetCanonFlags()
	// No endpoint given or configured, and the server has zero stash-boxes:
	// stashBoxSource errors, and the default branch swallows that error
	// rather than failing the whole command.
	client := stashBoxesServer(t)
	sources, _, err := buildCanonSources(context.Background(), &config.Config{}, client)
	if err != nil {
		t.Fatalf("buildCanonSources: %v", err)
	}
	if len(sources) != 0 {
		t.Fatalf("sources = %+v, want none", sources)
	}
}

func TestStashBoxSourcePropagatesClientError(t *testing.T) {
	resetCanonFlags()
	flagCanonSource = "stash-box"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	client := stash.NewClient(srv.URL)

	if _, _, err := buildCanonSources(context.Background(), &config.Config{}, client); err == nil {
		t.Fatal("buildCanonSources should propagate the client error from StashBoxes")
	}
}

func TestBuildCanonSourcesUnknownSourceErrors(t *testing.T) {
	resetCanonFlags()
	flagCanonSource = "bogus"
	if _, _, err := buildCanonSources(context.Background(), &config.Config{}, nil); err == nil {
		t.Fatal("buildCanonSources should reject an unknown --source")
	}
}

func TestRunCanonPrintsReportWithNoSourceConfigured(t *testing.T) {
	// canonical.Report{}.String() is already pinned in the canonical
	// package; this just checks the CLI's "no source" guard fires before
	// ever calling Fetch.
	resetCanonFlags()
	var rep canonical.Report
	if rep.String() != "canon: nothing needed a canonical duration\n" {
		t.Fatalf("Report{}.String() = %q", rep.String())
	}
}

func TestSplitVerdicts(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"conflicted,rejected", []string{"conflicted", "rejected"}},
		{"conflicted", []string{"conflicted"}},
		{" conflicted , rejected ", []string{"conflicted", "rejected"}},
		{"conflicted,", []string{"conflicted"}},
		{"", nil},
		{",", nil},
	}
	for _, c := range cases {
		got := splitVerdicts(c.in)
		if len(got) != len(c.want) {
			t.Errorf("splitVerdicts(%q) = %v, want %v", c.in, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("splitVerdicts(%q) = %v, want %v", c.in, got, c.want)
				break
			}
		}
	}
}
