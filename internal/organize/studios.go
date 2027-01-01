package organize

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Anastylosis/Custodian/internal/config"
	stash "github.com/Anastylosis/stash-go"
)

// StudioFinder lists a server's studios.
type StudioFinder interface {
	FindStudios(ctx context.Context, filter stash.StudioFilter, page, perPage int) ([]stash.Studio, int, error)
}

// StudioPaths reads every studio with its parents, topmost first, by studio
// id. It asks the server only when the template has a {studio_path}: the
// ledger keeps a scene's own studio alone.
func StudioPaths(ctx context.Context, cfg *config.OrganizeConfig, srv StudioFinder) (map[string][]string, error) {
	if !strings.Contains(cfg.PathTemplate, "{"+studioPath+"}") {
		return nil, nil
	}
	const perPage = 1000
	all := map[string]stash.Studio{}
	for page := 1; ; page++ {
		ss, total, err := srv.FindStudios(ctx, stash.StudioFilter{}, page, perPage)
		if err != nil {
			return nil, fmt.Errorf("organize: reading the studios: %w", err)
		}
		for _, st := range ss {
			all[st.ID] = st
		}
		if len(ss) == 0 || page*perPage >= total {
			break
		}
	}
	out := make(map[string][]string, len(all))
	for id := range all {
		var names []string
		for st, ok := all[id]; ok && len(names) < maxStudioDepth; {
			names = append(names, st.Name)
			if st.ParentStudio == nil {
				break
			}
			st, ok = all[st.ParentStudio.ID]
		}
		slices.Reverse(names)
		out[id] = names
	}
	return out, nil
}
