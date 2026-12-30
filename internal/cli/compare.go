package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/pictures"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
)

var flagCompareVerdict string

func newCompareCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "compare [signature...]",
		Short: "Say whether a group's copies look like the same footage",
		Long: `Compares the copies in a group by the small frames your media server made for
its seek bar, and prints for every two of them whether they show the same
footage, whether one runs longer, or that none was found in common. Unlike a
phash it copes with an added intro and with a longer or shorter cut.

It is a hint and changes nothing. A mirrored, cropped or very dark copy can look
like another video, and frames taken many seconds apart miss a small cut: look at
"custodian groups review" before ruling. The server has to have generated the
sheets (sprites).

Without a signature it goes over the groups of --verdict.`,
		RunE: runCompare,
	}
	cmd.Flags().StringVar(&flagCompareVerdict, "verdict", "probable,conflicted,mistag,rejected", "comma-separated verdicts to compare")
	cmd.Flags().StringVar(&flagGroupsLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

func runCompare(cmd *cobra.Command, args []string) error {
	_, l, srv, cleanup, err := loadLedgerForReading(flagGroupsLedger)
	if err != nil {
		return err
	}
	defer cleanup()
	ctx, stop := interruptible(cmd)
	defer stop()

	var groups []ledger.Group
	for _, a := range args {
		g, err := resolveSignature(ctx, l, a)
		if err != nil {
			return err
		}
		groups = append(groups, g)
	}
	if len(args) == 0 {
		for _, v := range splitVerdicts(flagCompareVerdict) {
			g, err := l.Groups(ctx, ledger.GroupFilter{Verdict: v})
			if err != nil {
				return err
			}
			groups = append(groups, g...)
		}
	}
	files, err := l.PrimaryFiles(ctx, allSceneIDs(groups))
	if err != nil {
		return err
	}
	out, s := cmd.OutOrStdout(), newSheets(srv)
	for _, g := range groups {
		pairs := pairsOf(g.SceneIDs)
		if len(pairs) == 0 {
			continue
		}
		fmt.Fprintf(out, "group %s (%s)\n", shortSignature(g.Signature), g.Verdict)
		for _, p := range pairs {
			if err := ctx.Err(); err != nil {
				return err
			}
			c := s.compare(ctx, p[0], p[1], files)
			line := fmt.Sprintf("  %s and %s: %s", p[0], p[1], c.found())
			if more := c.more(files); more != "" {
				line += " — " + more
			}
			fmt.Fprintln(out, line)
		}
	}
	return nil
}

// pairsOf is the pairs of scenes to compare: every two, or in a large group
// each against the first.
func pairsOf(ids []string) [][2]string {
	var out [][2]string
	for i := range ids {
		for j := i + 1; j < len(ids); j++ {
			if i == 0 || len(ids) <= 4 {
				out = append(out, [2]string{ids[i], ids[j]})
			}
		}
	}
	return out
}

// sheetFunc writes a scene's sheet of frames and its index.
type sheetFunc func(ctx context.Context, id string, sheet, index io.Writer) error

// sheets fetches scenes' strips of frames and keeps the last few.
type sheets struct {
	fetch sheetFunc // nil where the server offers none

	mu    sync.Mutex
	kept  map[string]pictures.Strip
	order []string
}

const (
	keptSheets    = 40
	maxSheetBytes = 32 << 20
)

func newSheets(srv server.Server) *sheets {
	s := &sheets{kept: map[string]pictures.Strip{}}
	switch c := srv.(type) {
	case interface {
		SceneSheet(ctx context.Context, id string, sheet, index io.Writer) error
	}:
		s.fetch = c.SceneSheet
	case *stash.Client:
		s.fetch = func(ctx context.Context, id string, sheet, index io.Writer) error {
			p, err := c.ScenePaths(ctx, id)
			if err != nil {
				return err
			}
			if _, _, err := c.Fetch(ctx, p.Sprite, sheet); err != nil {
				return err
			}
			_, _, err = c.Fetch(ctx, p.VTT, index)
			return err
		}
	}
	return s
}

var errSheetTooBig = errors.New("the sheet of frames is too big")

// capped is a buffer that refuses to grow past maxSheetBytes.
type capped struct{ bytes.Buffer }

func (c *capped) Write(p []byte) (int, error) {
	if c.Len()+len(p) > maxSheetBytes {
		return 0, errSheetTooBig
	}
	return c.Buffer.Write(p)
}

func (s *sheets) strip(ctx context.Context, id string) (pictures.Strip, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.kept[id]; ok {
		return st, nil
	}
	if s.fetch == nil {
		return nil, errors.New("this server offers no sheets of frames")
	}
	var sheet, index capped
	if err := s.fetch(ctx, id, &sheet, &index); err != nil {
		return nil, err
	}
	st, err := pictures.Parse(sheet.Bytes(), index.Bytes())
	if err != nil {
		return nil, err
	}
	if len(s.order) == keptSheets {
		delete(s.kept, s.order[0])
		s.order = s.order[1:]
	}
	s.kept[id], s.order = st, append(s.order, id)
	return st, nil
}

type comparison struct {
	a, b    string
	missing []string // the scenes without a readable sheet
	sa, sb  pictures.Strip
	pictures.Result
}

func (s *sheets) compare(ctx context.Context, a, b string, files map[string]ledger.PrimaryFile) comparison {
	c := comparison{a: a, b: b}
	for _, x := range []struct {
		id string
		to *pictures.Strip
	}{{a, &c.sa}, {b, &c.sb}} {
		st, err := s.strip(ctx, x.id)
		if err != nil {
			slog.Info("compare: no frames", "scene", x.id, "err", err)
			c.missing = append(c.missing, x.id)
		}
		*x.to = st
	}
	if len(c.missing) == 0 {
		c.Result = pictures.Compare(c.sa, c.sb, files[a].Duration, files[b].Duration)
	}
	return c
}

func (c comparison) found() string {
	if len(c.missing) > 0 {
		return "not compared"
	}
	return string(c.Kind)
}

// more is what the finding leaves open, for whoever has to rule on it.
func (c comparison) more(files map[string]ledger.PrimaryFile) string {
	if len(c.missing) > 0 {
		return "no frames for " + strings.Join(c.missing, " and ") + "; have your media server generate sprites"
	}
	switch c.Kind {
	case pictures.Longer:
		long, extra := c.a, files[c.a].Duration-files[c.b].Duration
		if extra < 0 {
			long, extra = c.b, -extra
		}
		return fmt.Sprintf("%s has %s more: a longer cut, or another video joined on", long, formatSceneDuration(extra))
	case pictures.Unsure:
		return "a few frames look alike, or there is too little to see; look yourself"
	}
	return ""
}
