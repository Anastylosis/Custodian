package stashfs

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	stash "github.com/Anastylosis/stash-go"
)

// graphqlStub stands in for Stash's /graphql, recording the request.
func graphqlStub(t *testing.T, reply string) (*stash.Client, *struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
	APIKey    string
}) {
	t.Helper()
	got := &struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
		APIKey    string
	}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, got); err != nil {
			t.Errorf("request body: %v", err)
		}
		got.APIKey = r.Header.Get("ApiKey")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return stash.NewClient(srv.URL, stash.WithAPIKey("placeholder-key")), got
}

func TestExecuteRunner(t *testing.T) {
	client, got := graphqlStub(t, `{"data":{"runPluginOperation":{"ok":true,"exists":true}}}`)
	fs := New(NewExecuteRunner(client), "")

	ok, err := fs.Exists(context.Background(), "/data/lib/Some Performer/clip.en.srt")
	if err != nil || !ok {
		t.Fatalf("Exists = %v, %v", ok, err)
	}
	if !strings.Contains(got.Query, "runPluginOperation(plugin_id: $plugin_id, args: $args)") {
		t.Errorf("query = %q", got.Query)
	}
	if got.Variables["plugin_id"] != "custodian-fs" {
		t.Errorf("plugin_id = %v", got.Variables["plugin_id"])
	}
	args, _ := got.Variables["args"].(map[string]any)
	if args["op"] != "exists" || args["path"] != "/data/lib/Some Performer/clip.en.srt" {
		t.Errorf("args = %v", args)
	}
	if got.APIKey != "placeholder-key" {
		t.Errorf("the request was not authenticated as the client: %q", got.APIKey)
	}
}

func TestExecuteRunner_Failures(t *testing.T) {
	ctx := context.Background()

	// What Stash says for a plugin id it does not know.
	client, _ := graphqlStub(t, `{"data":null,"errors":[{"message":"plugin with id custodian-fs not found"}]}`)
	_, err := New(NewExecuteRunner(client), "").Probe(ctx)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("Probe = %v", err)
	}

	client, _ = graphqlStub(t, `{"data":[]}`)
	if _, err := NewExecuteRunner(client).RunPluginOperation(ctx, "custodian-fs", nil); err == nil {
		t.Error("an undecodable data object must be an error")
	}

	if _, err := NewExecuteRunner(nil).RunPluginOperation(ctx, "custodian-fs", nil); err == nil {
		t.Error("a nil client must be an error, not a panic")
	}
	if _, err := NewExecuteRunner(client).RunPluginOperation(ctx, "", nil); err == nil {
		t.Error("an empty plugin id must be an error")
	}
}
