package fsplugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	stash "github.com/Anastylosis/stash-go"
)

// RootProvider reports the directories operations are confined to.
//
// It is an interface so tests can inject a temporary directory, and so the
// answer always comes from somewhere the caller of an operation does not
// control. The roots are never an argument: whoever can name their own root
// is not confined by it.
type RootProvider interface {
	Roots(ctx context.Context) ([]string, error)
}

// StaticRoots is a fixed list of roots.
type StaticRoots []string

// Roots returns the list.
func (s StaticRoots) Roots(context.Context) ([]string, error) { return s, nil }

// Querier is the one stash-go method the root lookup needs, narrowed so a
// test can answer it without a server.
type Querier interface {
	Execute(ctx context.Context, query string, variables map[string]any) (json.RawMessage, error)
}

// StashRoots asks Stash for its configured library paths.
//
// Stash's own configuration is the authority on purpose. The library roots
// are exactly the directories the operator already decided Stash may read and
// write, so the plugin grants nothing Stash did not already have, needs no
// setting of its own that could drift, and cannot be widened by anyone who
// cannot already reconfigure Stash.
type StashRoots struct {
	Client Querier
}

const rootsQuery = `{ configuration { general { stashes { path } } } }`

// Roots returns every configured library path, in Stash's order.
func (s StashRoots) Roots(ctx context.Context) ([]string, error) {
	if s.Client == nil {
		return nil, fmt.Errorf("no connection to Stash")
	}
	data, err := s.Client.Execute(ctx, rootsQuery, nil)
	if err != nil {
		return nil, err
	}
	var result struct {
		Configuration struct {
			General struct {
				Stashes []struct {
					Path string `json:"path"`
				} `json:"stashes"`
			} `json:"general"`
		} `json:"configuration"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("decoding Stash's library paths: %w", err)
	}
	out := make([]string, 0, len(result.Configuration.General.Stashes))
	for _, st := range result.Configuration.General.Stashes {
		if st.Path != "" {
			out = append(out, st.Path)
		}
	}
	return out, nil
}

// ServerConnection mirrors stash's pkg/plugin/common.StashServerConnection.
// Upstream gives these fields no json tags, so they arrive capitalised.
type ServerConnection struct {
	Scheme        string         `json:"Scheme"`
	Host          string         `json:"Host"`
	Port          int            `json:"Port"`
	SessionCookie *SessionCookie `json:"SessionCookie"`
	Dir           string         `json:"Dir"`
	PluginDir     string         `json:"PluginDir"`
}

// SessionCookie is the session Stash lends a plugin process for calling back.
type SessionCookie struct {
	Name  string `json:"Name"`
	Value string `json:"Value"`
}

// RootsFromConnection builds the provider a live plugin process uses: a
// stash-go client pointed back at the Stash that started it, authenticated
// with the session cookie it was handed.
//
// The cookie rather than an API key, because a plugin has no key unless an
// operator configures one, and this plugin has no settings. Cookies expiring
// mid-run is a long-task problem; one operation is one short process.
//
// Nothing is dialled, or even validated, until the first lookup: the version
// operation needs no roots and must answer on a connection that offers none.
func RootsFromConnection(sc ServerConnection) RootProvider {
	return connectionRoots{sc: sc}
}

type connectionRoots struct {
	sc ServerConnection
}

func (c connectionRoots) Roots(ctx context.Context) ([]string, error) {
	base, err := c.sc.baseURL()
	if err != nil {
		return nil, err
	}
	opts := []stash.Option{stash.WithHTTPClient(&http.Client{Timeout: 30 * time.Second})}
	if ck := c.sc.SessionCookie; ck != nil {
		opts = append(opts, stash.WithCookie(&http.Cookie{Name: ck.Name, Value: ck.Value}))
	}
	return StashRoots{Client: stash.NewClient(base, opts...)}.Roots(ctx)
}

// baseURL is the address to call Stash back on.
func (sc ServerConnection) baseURL() (string, error) {
	if sc.Host == "" || sc.Port == 0 {
		return "", fmt.Errorf("no server_connection in plugin input")
	}
	scheme := sc.Scheme
	if scheme == "" {
		scheme = "http"
	}
	host := sc.Host
	// A listen-on-everything address is not one to dial. Stash is expected to
	// have rewritten it already; repeating that costs nothing when it has.
	if host == "0.0.0.0" {
		host = "localhost"
	}
	return fmt.Sprintf("%s://%s:%d", scheme, host, sc.Port), nil
}
