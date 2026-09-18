package stashfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	stash "github.com/Anastylosis/stash-go"
)

// runPluginOperationMutation is Stash's direct entry point into a plugin,
// outside the task list. Its result type is `Any`: whatever the plugin put in
// its output, undecoded.
const runPluginOperationMutation = `mutation($plugin_id: ID!, $args: Map) { runPluginOperation(plugin_id: $plugin_id, args: $args) }`

// executeRunner reaches runPluginOperation through stash-go's raw Execute.
type executeRunner struct {
	client *stash.Client
}

// NewExecuteRunner returns a Runner over client.Execute.
//
// To be replaced by stash-go's own method: Client.RunPluginOperation exists
// upstream with this same signature but is not in the release custodian pins,
// so until the next one the mutation is spelled out here. At that release,
// pass the *stash.Client to New directly — it satisfies Runner as it stands —
// and delete this file. NEXT-steps.md tracks the same swap for ScrapeSceneURL.
func NewExecuteRunner(c *stash.Client) Runner {
	return &executeRunner{client: c}
}

func (r *executeRunner) RunPluginOperation(ctx context.Context, pluginID string, args map[string]any) (json.RawMessage, error) {
	if r.client == nil {
		return nil, errors.New("no Stash client")
	}
	if pluginID == "" {
		return nil, errors.New("no plugin id given")
	}
	data, err := r.client.Execute(ctx, runPluginOperationMutation, map[string]any{"plugin_id": pluginID, "args": args})
	if err != nil {
		return nil, err
	}
	var result struct {
		RunPluginOperation json.RawMessage `json:"runPluginOperation"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("decoding plugin operation result: %w", err)
	}
	return result.RunPluginOperation, nil
}
