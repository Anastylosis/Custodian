package organize

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"golang.org/x/text/unicode/norm"
)

// FilePreview is one file's move in full, as Execute would make it now.
type FilePreview struct {
	Entry
	// Sidecars are the subtitles that move with it; one with Shared set stays.
	Sidecars []sidecar.PlannedMove
	// AlreadyThere: the file is at its target, and only the ledger and any
	// subtitle left behind have still to follow.
	AlreadyThere bool
	// Note is why the subtitles beside the file could not be looked at.
	Note string
	// Blocked is why Execute would leave the file where it is, "" when it moves.
	Blocked string
	// Plan is a digest of all this, for Options.Approved; "" when blocked.
	Plan string
}

// FileResult is what Execute did with one file.
type FileResult struct {
	Entry
	// Outcome is moved, already_there, changed (Options.Approved) or failed.
	Outcome string
	Detail  string
}

var errChanged = errors.New("it is not what the preview showed any more — left where it is; preview it again")

// Preview looks at every file of plan as Execute would, on the server and in
// the library, and changes nothing. An error means the library cannot be
// reached: Execute would stop there too.
func Preview(ctx context.Context, client server.Server, l *ledger.Ledger, plan *ApplyPlan, mover *sidecar.Mover) ([]FilePreview, error) {
	a := &applier{client: client, l: l, mover: mover}
	var out []FilePreview
	for _, e := range plan.all() {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		p, err := a.preview(ctx, e)
		if err != nil {
			return out, err
		}
		out = append(out, p)
		if stop := a.watch.Stopped(); stop != nil {
			return out, stop
		}
	}
	return out, nil
}

func (p *ApplyPlan) all() []Entry {
	return append(append(make([]Entry, 0, len(p.Moves)+len(p.Renames)), p.Moves...), p.Renames...)
}

func (a *applier) preview(ctx context.Context, e Entry) (FilePreview, error) {
	p := FilePreview{Entry: e}
	sc, found, err := a.client.FindScene(ctx, e.SceneID)
	if err != nil {
		return p, fmt.Errorf("organize: finding scene %s: %w", e.SceneID, err)
	}
	if !found {
		p.Blocked = "its scene is gone from the server since the last sync"
		return p, nil
	}
	pf := sc.PrimaryFile()
	switch {
	case pf == nil || pf.ID != e.FileID:
		p.Blocked = "the scene has another file on the server than at the last sync"
		return p, nil
	case pf.Path != e.CurrentPath && pf.Path != e.TargetPath:
		p.Blocked = fmt.Sprintf("it was moved since the last sync, to %s", pf.Path)
		return p, nil
	}

	moves, sideErr := a.mover.Plan(ctx, e.CurrentPath, e.TargetPath)
	switch atTarget(ctx, a.mover, a.l, e, sideErr) {
	case sidecar.FileOther:
		a.watch.Observe(nil)
		p.Blocked = "another file of that name, another size, is at the target"
		return p, nil
	case sidecar.FilePresent:
		moves, err = a.mover.PlanLeftBehind(ctx, e.CurrentPath, e.TargetPath)
		a.watch.Observe(err)
		if err != nil {
			p.Blocked = fmt.Sprintf("the folder it was in could not be looked at: %v", err)
			return p, nil
		}
		p.AlreadyThere = true
	default:
		if a.watch.Observe(sideErr) {
			p.Blocked = sideErr.Error()
			return p, nil
		}
		if sideErr == nil && norm.NFC.String(e.TargetPath) != norm.NFC.String(e.CurrentPath) {
			// The server refuses to overwrite it; better to know before.
			if st, err := a.mover.Find(ctx, e.TargetPath, 0); err == nil && st != sidecar.FileAbsent {
				p.Blocked = "a file of that name is at the target already"
				return p, nil
			}
		}
		if sideErr != nil {
			p.Note = fmt.Sprintf("could not look for subtitles beside it: %v", sideErr)
		}
	}
	p.Sidecars = moves

	// What the server says about the scene is part of it: the name the file
	// gets was made from that.
	names := make([]string, 0, len(sc.Performers))
	for _, pr := range sc.Performers {
		names = append(names, pr.Name)
	}
	studio := ""
	if sc.Studio != nil {
		studio = sc.Studio.Name
	}
	b, err := json.Marshal([]any{e, pf.Path, pf.Size, sc.Title, sc.Date, studio, names, p.AlreadyThere, p.Note != "", moves})
	if err != nil {
		return p, err
	}
	sum := sha256.Sum256(b)
	p.Plan = hex.EncodeToString(sum[:16])
	return p, nil
}

// stillApproved asks again, right before the move.
func (a *applier) stillApproved(ctx context.Context, e Entry) error {
	if a.approved == nil {
		return nil
	}
	p, err := a.preview(ctx, e)
	if err != nil {
		return err
	}
	if p.Plan == "" || p.Plan != a.approved[e.FileID] {
		return errChanged
	}
	return nil
}
