// Package mirror pages Stash's scene library into the ledger, incrementally
// by default and in full when asked.
package mirror

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
)

// defaultPerPage is used when Options.PerPage is unset.
const defaultPerPage = 500

// MaxPerPage is the largest page Sync will request. Stash itself sets no
// ceiling, so without one a mistyped --per-page asks for the whole library in
// one response and holds it in one ledger transaction.
const MaxPerPage = 2000

// ErrLibraryMoved is returned, wrapped, by a sync whose pages do not add up
// to the total Stash reported. What it fetched is stored; nothing was
// tombstoned and the high-water mark was not moved.
var ErrLibraryMoved = errors.New("the library changed while it was being paged")

// sinceOverlap is how far behind the high-water mark an incremental sync
// asks again, on top of the length of the run that set the mark (see
// sinceFor). Stash's filter is exclusive and its timestamps can share a
// second, so asking from the mark itself could skip a scene written in the
// mark's own second. Re-fetching a minute's worth of scenes costs nothing;
// skipping one hides it until the next --full.
const sinceOverlap = time.Minute

// stashLocalLayout is the zone-less notation Stash also writes and accepts,
// next to RFC 3339.
const stashLocalLayout = "2006-01-02 15:04:05"

// Options controls one Sync call.
type Options struct {
	// Full resyncs the whole library and tombstones what it didn't see.
	Full bool
	// PerPage is the page size requested from Stash. Defaults to 500, and
	// may not exceed MaxPerPage.
	PerPage int
	// Progress, if set, is called after each page with the distinct scenes
	// fetched so far and the total that page reported.
	Progress func(done, total int)
}

// Report summarises one Sync call.
type Report struct {
	Kind  string // "full" | "incremental"
	Since string
	// FullReason says why a sync that was not asked to be full is one.
	FullReason string
	Pages      int
	Scenes     int
	Files      int
	Gone       int
	Duration   time.Duration
	// PreviousFailed describes the sync before this one when it failed or
	// was interrupted, and is empty otherwise.
	PreviousFailed string
}

// Sync pages Stash's scenes into the ledger and records a run. On a mid-page
// error it still finishes the run with what it saw so far, recording the
// error in the run's notes, and returns the partial Report alongside it.
//
// The same goes for a run whose pages do not add up to the total Stash
// reported (ErrLibraryMoved): pages are fetched sorted by path, over minutes
// on a large library, and a scan or clean running in Stash meanwhile shifts
// rows across page boundaries, so a scene can be skipped without any request
// failing. Such a run keeps its upserts, but "not seen" does not mean "gone"
// — it tombstones nothing — and it does not move the high-water mark past a
// scene it may have skipped.
func Sync(ctx context.Context, client server.Server, l *ledger.Ledger, opts Options) (Report, error) {
	start := time.Now()
	perPage := opts.PerPage
	if perPage <= 0 {
		perPage = defaultPerPage
	}
	if perPage > MaxPerPage {
		return Report{}, fmt.Errorf("mirror: per-page %d is over the limit of %d", perPage, MaxPerPage)
	}

	previous, err := l.LastRunOfKind(ctx, "full", "incremental")
	if err != nil {
		return Report{}, fmt.Errorf("mirror: reading the previous sync: %w", err)
	}
	full, forcedReason := opts.Full, ""
	if fo, ok := client.(server.FullSyncOnly); ok && !full {
		full, forcedReason = true, fo.FullSyncOnly()
	}
	st, err := resolveStart(ctx, l, full)
	if err != nil {
		return Report{}, err
	}
	if forcedReason != "" {
		st.fullReason = forcedReason
	}
	kind, since := st.kind, st.since

	version, err := client.Version(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("mirror: reading the server version: %w", err)
	}

	runID, err := l.BeginRun(ctx, kind, since)
	if err != nil {
		return Report{}, fmt.Errorf("mirror: beginning run: %w", err)
	}

	filter := stash.SceneFilter{}
	if since != "" {
		filter.UpdatedAfter = since
	}

	// An incremental run only asks for what is newer than the mark, so it
	// carries the mark forward and raises it; a full run observes the whole
	// library and sets it afresh.
	seen := tally{ids: map[string]struct{}{}, mark: st.mark}
	syncErr := syncPages(ctx, client, l, runID, filter, perPage, opts.Progress, &seen)
	if syncErr == nil {
		syncErr = seen.reconcile()
	}

	var goneScenes int
	var notes string
	if syncErr == nil {
		goneScenes, notes, syncErr = tombstoneIfFull(ctx, l, runID, kind)
	}
	if syncErr != nil {
		notes = syncErr.Error()
	}

	if err := l.FinishRun(ctx, runID, ledger.RunSummary{
		ScenesSeen:   len(seen.ids),
		FilesSeen:    seen.files,
		ScenesGone:   goneScenes,
		StashVersion: version,
		Notes:        notes,
		// Only a run that reached everything it asked for may move the
		// mark: what a failed one did not reach can be older than what it
		// stored.
		Complete:  syncErr == nil,
		HighWater: seen.mark.raw,
	}); err != nil {
		return Report{}, fmt.Errorf("mirror: finishing run: %w", err)
	}

	report := Report{
		Kind:     kind,
		Since:    since,
		Pages:    seen.pages,
		Scenes:   len(seen.ids),
		Files:    seen.files,
		Gone:     goneScenes,
		Duration: time.Since(start),

		FullReason:     st.fullReason,
		PreviousFailed: describeFailed(previous),
	}
	return report, syncErr
}

// describeFailed says what became of the sync before this one when it did
// not complete, so the operator learns that the ledger was left partial —
// the failed run's own error scrolled past in some earlier terminal.
func describeFailed(previous *ledger.Run) string {
	switch {
	case previous == nil || previous.Complete:
		return ""
	case previous.FinishedAt == "":
		return fmt.Sprintf("run %d (%s, started %s) was interrupted", previous.ID, previous.Kind, previous.StartedAt)
	default:
		return fmt.Sprintf("run %d (%s, started %s) failed: %s", previous.ID, previous.Kind, previous.StartedAt, previous.Notes)
	}
}

// highWater is the newest scene.updated_at observed so far: raw as Stash
// wrote it, which is what gets stored and sent back, and at for comparing —
// RFC 3339 strings with different offsets do not sort chronologically.
type highWater struct {
	raw string
	at  time.Time
}

// observe raises the mark to updatedAt if that is newer. A timestamp that
// cannot be read is skipped: a lower mark only re-fetches.
func (h *highWater) observe(updatedAt string) {
	at, _, ok := parseStashTime(updatedAt)
	if !ok {
		return
	}
	if h.raw == "" || at.After(h.at) {
		h.raw, h.at = updatedAt, at
	}
}

// parseStashTime reads a timestamp in either notation Stash uses and
// returns the layout to write it back in. The zone-less one is read as UTC:
// it is only ever shifted by a duration and formatted again, never compared
// with the workstation's clock.
func parseStashTime(s string) (at time.Time, layout string, ok bool) {
	for _, layout := range []string{time.RFC3339, stashLocalLayout} {
		if at, err := time.Parse(layout, s); err == nil {
			return at, layout, true
		}
	}
	return time.Time{}, "", false
}

// start is how one Sync call begins.
type start struct {
	kind  string // "full" | "incremental"
	since string
	// mark is the high-water mark an incremental run carries forward.
	mark highWater
	// fullReason is set when the run is full without having been asked.
	fullReason string
}

// resolveStart decides full vs. incremental and, for incremental, the since
// filter — from the last sync that COMPLETED, never from the scene rows: a
// sync that failed part-way has stored scenes newer than ones it never
// reached. Whenever the mark cannot be trusted the run is full instead.
func resolveStart(ctx context.Context, l *ledger.Ledger, full bool) (start, error) {
	if full {
		return start{kind: "full"}, nil
	}
	last, err := l.LastCompleteSync(ctx)
	if err != nil {
		return start{}, fmt.Errorf("mirror: reading the last complete sync: %w", err)
	}
	if last == nil {
		return start{kind: "full", fullReason: "no sync has completed yet"}, nil
	}
	if last.HighWater == "" {
		return start{kind: "full", fullReason: fmt.Sprintf("run %d, the last complete sync, recorded no high-water mark", last.ID)}, nil
	}
	since, ok := sinceFor(last)
	if !ok {
		return start{kind: "full", fullReason: fmt.Sprintf("run %d's high-water mark %q or its times cannot be read", last.ID, last.HighWater)}, nil
	}
	mark := highWater{}
	mark.observe(last.HighWater)
	return start{kind: "incremental", since: since, mark: mark}, nil
}

// sinceFor is the updated_at filter that follows run: its mark, pulled back
// by how long the run took and by sinceOverlap.
//
// The run's length matters because a scene edited while the run was paging,
// after its own page had been fetched, carries an updated_at later than the
// run's start but possibly earlier than the newest one the run went on to
// observe — asking from the mark would skip that edit. Nothing edited before
// the run began can have been missed, and the mark is no later than the
// run's end, so mark minus length is no later than its beginning. Only the
// length is taken from the workstation's clock, never a point in time: the
// two clocks need not agree.
func sinceFor(run *ledger.Run) (string, bool) {
	mark, layout, ok := parseStashTime(run.HighWater)
	if !ok {
		return "", false
	}
	started, err := time.Parse(time.RFC3339, run.StartedAt)
	if err != nil {
		return "", false
	}
	finished, err := time.Parse(time.RFC3339, run.FinishedAt)
	if err != nil || finished.Before(started) {
		return "", false
	}
	// Both are stored in whole seconds, so the run may have been up to a
	// second longer than their difference.
	took := finished.Sub(started) + time.Second
	return mark.Add(-took - sinceOverlap).Format(layout), true
}

// tally is what one run's pages added up to.
type tally struct {
	pages int
	files int
	// ids are the distinct scenes fetched. A row that shifted onto a later
	// page arrives twice and must not count twice, or it would mask a row
	// that shifted the other way and never arrived.
	ids map[string]struct{}
	// firstTotal and lastTotal are the counts the first and the last page
	// reported for the whole query.
	firstTotal, lastTotal int
	// mark is the newest updated_at observed.
	mark highWater
}

// reconcile checks the pages against the total Stash reported for them. Any
// difference means rows were added or removed while the run was paging: a
// removal ahead of the cursor pulls the next row back over a page boundary,
// where no later page will return it.
//
// It cannot catch everything — one scene removed and another added can
// leave both numbers where they were — which is one more reason to run
// --full while Stash is idle.
func (t *tally) reconcile() error {
	const advice = "what was fetched is stored, but nothing was tombstoned and the high-water mark was not moved — " +
		"re-run when Stash is idle (no scan, clean or generate task running)"
	switch {
	case t.firstTotal != t.lastTotal:
		return fmt.Errorf("mirror: the total Stash reported went from %d to %d scenes between pages: %w; %s",
			t.firstTotal, t.lastTotal, ErrLibraryMoved, advice)
	case len(t.ids) != t.lastTotal:
		return fmt.Errorf("mirror: Stash reported %d scenes but %d arrived: %w; %s",
			t.lastTotal, len(t.ids), ErrLibraryMoved, advice)
	}
	return nil
}

// syncPages pages through every scene matching filter, upserting each page
// in its own ledger transaction and adding it to seen.
func syncPages(ctx context.Context, client server.Server, l *ledger.Ledger, runID int64,
	filter stash.SceneFilter, perPage int, progress func(done, total int), seen *tally) error {
	for page := 1; ; page++ {
		records, total, err := client.FindScenes(ctx, filter, page, perPage)
		if err != nil {
			return fmt.Errorf("mirror: fetching scenes (page %d): %w", page, err)
		}
		seen.pages++
		if page == 1 {
			seen.firstTotal = total
		}
		seen.lastTotal = total
		if len(records) == 0 {
			return nil
		}

		if err := l.UpsertScenes(ctx, runID, records); err != nil {
			return fmt.Errorf("mirror: upserting page %d: %w", page, err)
		}
		for _, r := range records {
			if _, again := seen.ids[r.ID]; again {
				continue
			}
			seen.ids[r.ID] = struct{}{}
			seen.files += len(r.Files)
			seen.mark.observe(r.UpdatedAt)
		}

		if progress != nil {
			progress(len(seen.ids), total)
		}
		if len(records) < perPage {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// tombstoneIfFull marks scenes and files unseen by this run as gone. Only
// meaningful for a full sync — an incremental one never asked about most of
// the library.
func tombstoneIfFull(ctx context.Context, l *ledger.Ledger, runID int64, kind string) (goneScenes int, notes string, err error) {
	if kind != "full" {
		return 0, "", nil
	}
	goneScenes, goneFiles, err := l.TombstoneUnseen(ctx, runID)
	if err != nil {
		return 0, "", fmt.Errorf("mirror: tombstoning unseen: %w", err)
	}
	return goneScenes, fmt.Sprintf("tombstoned %d scenes, %d files", goneScenes, goneFiles), nil
}
