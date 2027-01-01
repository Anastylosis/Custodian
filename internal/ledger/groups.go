package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Verdict values a policy can reach. probable/rejected arrive with later
// generators.
const (
	VerdictCertain    = "certain"
	VerdictConflicted = "conflicted"
	VerdictDismissed  = "dismissed"

	// VerdictPartial is where evidence.Rejudge leaves a group when one
	// scene matches its canonical duration and every other is materially
	// shorter (REBUILD.md §4.2): a clip, trailer or split part. `plan`
	// still chooses a keeper here, restricted to the matching copies.
	VerdictPartial = "partial"

	// VerdictMistag is where evidence.Rejudge leaves a group when a scene
	// runs longer than its canonical, or the group's canonicals disagree
	// with each other. The fix is metadata, not deletion: `apply` tags
	// every scene in the group rather than quarantining any of them.
	VerdictMistag = "mistag"

	// VerdictQuarantined is where `apply` leaves a group: the losers are
	// tagged and their files sit in the quarantine directory, still in
	// Stash and still on disk. Nothing has been deleted, so "applied"
	// would name something that did not happen.
	VerdictQuarantined = "quarantined"

	// VerdictReclaimed is where `prune` leaves a group: the losers were
	// merged into the keeper and their files deleted from disk.
	VerdictReclaimed = "reclaimed"

	// VerdictProbable is a phash/filename/title_date group whose durations
	// agree but carries no shared_stash_id evidence to make it certain —
	// review-only: `plan` never chooses a keeper for one (REBUILD.md §4.2).
	VerdictProbable = "probable"

	// VerdictRejected is a group whose scenes carry different stash_ids for
	// the same endpoint (evidence stash_id_conflict) — a candidate stash-box
	// mis-tag. Stays visible; never dropped.
	VerdictRejected = "rejected"
)

// Evidence is one fact a generator found supporting or informing a
// candidate_group's verdict.
type Evidence struct {
	Generator string
	Kind      string
	Detail    string
	Value     *float64
}

// Group is a duplicate-candidate group: the scenes evidence ties together,
// the evidence itself, the verdict a policy reached, and — once `plan` has
// run — the keeper it chose and the steps that decided it.
type Group struct {
	Signature   string
	SceneIDs    []string
	Evidence    []Evidence
	Verdict     string
	Reason      string
	Reclaimable int64
	Keeper      string
	Steps       []Step

	// AppliedRun is the run that quarantined or reclaimed the group, and
	// AppliedAt when that run started. Both are zero until `apply` acts.
	AppliedRun int64
	AppliedAt  string
}

// Step is one rule internal/keeper evaluated while choosing a group's
// keeper: the rule's name, what it decided, and why.
type Step struct {
	Rule    string
	Outcome string
	Detail  string
}

// GroupFilter narrows Groups.
type GroupFilter struct {
	Verdict     string
	IncludeGone bool

	// AppliedBefore keeps only groups whose applying run started before
	// this instant — how `prune` finds quarantines old enough to reclaim.
	// The zero time means "no age filter".
	AppliedBefore time.Time
}

// ErrSettledGroup refuses a verdict change on a group apply or prune acted on:
// its keeper and steps are what prune and undo read.
var ErrSettledGroup = errors.New("ledger: group was acted on; undo it first")

// terminalVerdictList is the SQL literal set of verdicts a scan must leave
// alone: `apply` writes quarantined and `prune` writes reclaimed, and both
// sit outside the scan's authority.
//
// A scan re-finds a quarantined group — the losers' files moved, but their
// oshashes did not, so the signature is unchanged — and without this it
// would upsert the group straight back to `certain`, or tombstone it when a
// generator no longer matched. Either one hides the group from `prune`,
// which selects on verdict = quarantined and gone_run IS NULL, stranding
// every quarantined file with nothing left to reclaim it. Tombstoning a
// reclaimed group likewise drops it out of `status`'s reclaimed total.
//
// ReplaceGroups therefore skips these signatures entirely rather than only
// preserving the verdict column: the scenes, evidence and steps belong to
// the run that acted, and `prune` reads the scene list back.
const terminalVerdictList = `'` + VerdictQuarantined + `', '` + VerdictReclaimed + `'`

// ReplaceGroups upserts groups seen this run and marks gone_run on any
// candidate_group not seen — wholesale for the run, the way TombstoneUnseen
// treats scenes.
//
// The verdict and the evidence written are whatever the scan hands over, all
// of it replaced. Nothing rejudge-derived is preserved here, deliberately: a
// stored `partial` and its canonical_duration rows name scene ids, durations
// and canonicals as they were when it was judged, and a sync since may have
// changed any of them. evidence.Run instead makes the canonical judgement
// again for every group it writes, through the code Rejudge uses, so the
// group arrives here already `partial` or `mistag` with fresh rows — and a
// scan can no longer turn a clip back into a `certain` quality contest. What
// must not survive a changed judgement is the keeper — see staleChoice.
func (l *Ledger) ReplaceGroups(ctx context.Context, runID int64, groups []Group) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ledger: beginning ReplaceGroups transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmts, err := prepareGroupStatements(ctx, tx)
	if err != nil {
		return err
	}
	defer stmts.close()

	terminal, err := terminalSignatures(ctx, tx)
	if err != nil {
		return err
	}

	for _, g := range groups {
		// A group apply or prune has already acted on is not the scan's to
		// rewrite: leaving it whole keeps its verdict, its keeper's losers
		// and its evidence exactly as the run that acted recorded them.
		if terminal[g.Signature] {
			continue
		}
		if err := stmts.upsertGroup(ctx, runID, g); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE candidate_group SET gone_run = ? WHERE seen_run < ? AND gone_run IS NULL
			AND verdict NOT IN (`+terminalVerdictList+`)`,
		runID, runID); err != nil {
		return fmt.Errorf("ledger: tombstoning gone candidate_groups: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("ledger: committing ReplaceGroups: %w", err)
	}
	return nil
}

// TerminalSignatures reads the groups a scan must leave alone, so a caller
// can drop them before judging rather than have ReplaceGroups discard the
// work afterwards — and so a scan's summary does not report groups it will
// not write.
func (l *Ledger) TerminalSignatures(ctx context.Context) (map[string]bool, error) {
	return scanTerminalSignatures(l.db.QueryContext(ctx,
		`SELECT signature FROM candidate_group WHERE verdict IN (`+terminalVerdictList+`)`))
}

// terminalSignatures reads the groups a scan must leave alone.
func terminalSignatures(ctx context.Context, tx *sql.Tx) (map[string]bool, error) {
	return scanTerminalSignatures(tx.QueryContext(ctx,
		`SELECT signature FROM candidate_group WHERE verdict IN (`+terminalVerdictList+`)`))
}

func scanTerminalSignatures(rows *sql.Rows, err error) (map[string]bool, error) {
	if err != nil {
		return nil, fmt.Errorf("ledger: reading terminal candidate_groups: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := map[string]bool{}
	for rows.Next() {
		var sig string
		if err := rows.Scan(&sig); err != nil {
			return nil, fmt.Errorf("ledger: scanning terminal candidate_group: %w", err)
		}
		out[sig] = true
	}
	return out, rows.Err()
}

type groupStatements struct {
	prior    *sql.Stmt
	canon    *sql.Stmt
	group    *sql.Stmt
	delScene *sql.Stmt
	insScene *sql.Stmt
	delEv    *sql.Stmt
	insEv    *sql.Stmt
	delStep  *sql.Stmt
	insStep  *sql.Stmt
}

func prepareGroupStatements(ctx context.Context, tx *sql.Tx) (*groupStatements, error) {
	prep := func(query string) (*sql.Stmt, error) { return tx.PrepareContext(ctx, query) }

	var s groupStatements
	var err error
	for _, step := range []struct {
		dst   **sql.Stmt
		query string
	}{
		{&s.prior, `SELECT verdict, keeper, gone_run IS NOT NULL FROM candidate_group WHERE signature = ?`},
		{&s.canon, storedCanonicalEvidence},
		// The trailing parameter says whether the stored keeper is stale;
		// excluded carries no such column, so it rides in as a literal.
		{&s.group, `INSERT INTO candidate_group(signature, verdict, reason, reclaimable, seen_run, gone_run)
				VALUES(?, ?, ?, ?, ?, NULL)
			ON CONFLICT(signature) DO UPDATE SET
				verdict = excluded.verdict, reason = excluded.reason,
				reclaimable = excluded.reclaimable, seen_run = excluded.seen_run, gone_run = NULL,
				keeper = CASE WHEN ? THEN NULL ELSE keeper END`},
		{&s.delScene, `DELETE FROM candidate_scene WHERE signature = ?`},
		{&s.insScene, `INSERT INTO candidate_scene(signature, scene_id) VALUES(?, ?)`},
		{&s.delEv, `DELETE FROM candidate_evidence WHERE signature = ?`},
		{&s.insEv, `INSERT INTO candidate_evidence(signature, generator, kind, detail, value) VALUES(?, ?, ?, ?, ?)`},
		{&s.delStep, `DELETE FROM candidate_step WHERE signature = ?`},
		{&s.insStep, `INSERT INTO candidate_step(signature, ord, rule, outcome, detail) VALUES(?, ?, ?, ?, ?)`},
	} {
		*step.dst, err = prep(step.query)
		if err != nil {
			s.close()
			return nil, fmt.Errorf("ledger: preparing candidate_group statements: %w", err)
		}
	}
	return &s, nil
}

func (s *groupStatements) close() {
	for _, stmt := range []*sql.Stmt{s.prior, s.canon, s.group, s.delScene, s.insScene, s.delEv, s.insEv, s.delStep, s.insStep} {
		if stmt != nil {
			_ = stmt.Close()
		}
	}
}

func (s *groupStatements) upsertGroup(ctx context.Context, runID int64, g Group) error {
	stale, err := s.staleChoice(ctx, g)
	if err != nil {
		return err
	}
	if _, err := s.group.ExecContext(ctx, g.Signature, g.Verdict, g.Reason, g.Reclaimable, runID, stale); err != nil {
		return fmt.Errorf("ledger: upserting candidate_group %s: %w", g.Signature, err)
	}
	if stale {
		if _, err := s.delStep.ExecContext(ctx, g.Signature); err != nil {
			return fmt.Errorf("ledger: clearing stale candidate_step for %s: %w", g.Signature, err)
		}
	}

	if _, err := s.delScene.ExecContext(ctx, g.Signature); err != nil {
		return fmt.Errorf("ledger: clearing candidate_scene for %s: %w", g.Signature, err)
	}
	// A generator fed a scene twice — the ledger has held scenes with two
	// live primary files — lists it twice here. That is one member, not a
	// primary-key violation that rolls back every other group of the scan.
	listed := make(map[string]bool, len(g.SceneIDs))
	for _, id := range g.SceneIDs {
		if listed[id] {
			continue
		}
		listed[id] = true
		if _, err := s.insScene.ExecContext(ctx, g.Signature, id); err != nil {
			return fmt.Errorf("ledger: adding candidate_scene to %s: %w", g.Signature, err)
		}
	}

	if _, err := s.delEv.ExecContext(ctx, g.Signature); err != nil {
		return fmt.Errorf("ledger: clearing candidate_evidence for %s: %w", g.Signature, err)
	}
	for _, e := range g.Evidence {
		if _, err := s.insEv.ExecContext(ctx, g.Signature, e.Generator, e.Kind, e.Detail, nullableFloat(e.Value)); err != nil {
			return fmt.Errorf("ledger: adding candidate_evidence to %s: %w", g.Signature, err)
		}
	}

	// Steps are normally written by `plan` (SetChoice), but a generator can
	// pre-populate them at scan time — the multifile generator's file_choice
	// step, which names the surviving file rather than a scene keeper. Only
	// touch candidate_step when the group actually carries any, so `plan`
	// still owns the common case untouched.
	if len(g.Steps) == 0 {
		return nil
	}
	if _, err := s.delStep.ExecContext(ctx, g.Signature); err != nil {
		return fmt.Errorf("ledger: clearing candidate_step for %s: %w", g.Signature, err)
	}
	for i, st := range g.Steps {
		if _, err := s.insStep.ExecContext(ctx, g.Signature, i, st.Rule, st.Outcome, st.Detail); err != nil {
			return fmt.Errorf("ledger: adding candidate_step to %s: %w", g.Signature, err)
		}
	}
	return nil
}

// staleChoice reports whether the keeper and steps already stored for g's
// signature no longer fit the group being written, and so must go with this
// upsert rather than ride along under it:
//
//   - the verdict changed. A keeper is chosen under one verdict's rules —
//     `plan` restricts a `partial` group to its complete copies and nothing
//     else — so a choice made while the group was `conflicted` may name the
//     clip. An unchanged verdict keeps its plan: a plain rescan wipes nothing.
//   - the group stays `partial` but its complete copies are not the ones the
//     keeper was chosen among — see completeCopiesChanged.
//   - the keeper is no longer a member. A signature is file oshashes and
//     survives Stash re-creating a scene under a new id; the keeper is a
//     scene id and does not, and `apply` makes a loser of every member that
//     is not the keeper.
//
// Either way the group falls back to "no keeper stored", which `apply`
// refuses until `plan` has run again.
func (s *groupStatements) staleChoice(ctx context.Context, g Group) (bool, error) {
	var verdict string
	var keeper sql.NullString
	var wasGone bool
	switch err := s.prior.QueryRowContext(ctx, g.Signature).Scan(&verdict, &keeper, &wasGone); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("ledger: reading candidate_group %s before its upsert: %w", g.Signature, err)
	}
	// A group the scan had dropped comes back without the keeper chosen then:
	// the groups planned while it was gone may have decided its copies.
	if verdict != g.Verdict || wasGone {
		return true, nil
	}
	if keeper.String == "" {
		return false, nil
	}
	if !containsID(g.SceneIDs, keeper.String) {
		return true, nil
	}
	return completeCopiesChanged(ctx, s.canon, g.Signature, g.Verdict, g.Evidence)
}

func containsID(ids []string, id string) bool {
	for _, have := range ids {
		if have == id {
			return true
		}
	}
	return false
}

// canonicalGenerator names the evidence rows a judgement against canonical
// runtimes writes: one canonical_duration row per scene, and the
// stash_id_resolved row of a settled conflict.
const canonicalGenerator = "canonical_duration"

// completeCopiesChanged reports whether a group staying `partial` is about
// to have its canonical_duration evidence rewritten to something else. That
// evidence is the list of complete copies `plan` restricted the keeper to,
// so under an unchanged verdict it is the one thing that can still turn the
// stored keeper into the clip: a canonical that was corrected, or a file
// that was replaced, moves "match" from one scene to the other. Any
// difference counts — working out whether the keeper happens to survive it
// is `plan`'s job, and it is one command away.
//
// Only `partial` reads its evidence this way. A `certain` group's keeper is
// chosen on quality alone, so its canonical rows coming or going changes
// nothing about the choice.
func completeCopiesChanged(ctx context.Context, stored *sql.Stmt, signature, verdict string, evidence []Evidence) (bool, error) {
	if verdict != VerdictPartial {
		return false, nil
	}
	rows, err := stored.QueryContext(ctx, signature)
	if err != nil {
		return false, fmt.Errorf("ledger: reading canonical_duration evidence for %s: %w", signature, err)
	}
	defer func() { _ = rows.Close() }()

	var have []string
	for rows.Next() {
		var detail string
		if err := rows.Scan(&detail); err != nil {
			return false, fmt.Errorf("ledger: scanning canonical_duration evidence for %s: %w", signature, err)
		}
		have = append(have, detail)
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("ledger: reading canonical_duration evidence for %s: %w", signature, err)
	}

	var want []string
	for _, e := range evidence {
		if e.Generator == canonicalGenerator {
			want = append(want, e.Detail)
		}
	}
	sort.Strings(have)
	sort.Strings(want)
	if len(have) != len(want) {
		return true, nil
	}
	for i := range have {
		if have[i] != want[i] {
			return true, nil
		}
	}
	return false, nil
}

// storedCanonicalEvidence is completeCopiesChanged's read.
const storedCanonicalEvidence = `SELECT detail FROM candidate_evidence WHERE signature = ? AND generator = '` + canonicalGenerator + `'`

// ExistingSignatures returns every signature candidate_group has ever held
// (live or gone) — what `scan` uses to report a generator's yield as new vs.
// already known.
func (l *Ledger) ExistingSignatures(ctx context.Context) (map[string]bool, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT signature FROM candidate_group`)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying existing candidate_group signatures: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := map[string]bool{}
	for rows.Next() {
		var sig string
		if err := rows.Scan(&sig); err != nil {
			return nil, fmt.Errorf("ledger: scanning candidate_group signature: %w", err)
		}
		out[sig] = true
	}
	return out, rows.Err()
}

// LiveVerdicts maps every live group's signature to its stored verdict.
func (l *Ledger) LiveVerdicts(ctx context.Context) (map[string]string, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT signature, verdict FROM candidate_group WHERE gone_run IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying live verdicts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := map[string]string{}
	for rows.Next() {
		var sig, v string
		if err := rows.Scan(&sig, &v); err != nil {
			return nil, fmt.Errorf("ledger: scanning live verdict: %w", err)
		}
		out[sig] = v
	}
	return out, rows.Err()
}

// Groups returns candidate groups matching filter, each with its scenes and
// evidence populated.
func (l *Ledger) Groups(ctx context.Context, filter GroupFilter) ([]Group, error) {
	query := `SELECT g.signature, g.verdict, g.reason, g.reclaimable, g.keeper,
	                 g.applied_run, r.started_at
	          FROM candidate_group g
	          LEFT JOIN run r ON r.id = g.applied_run
	          WHERE 1=1`
	var args []any
	if !filter.IncludeGone {
		query += ` AND g.gone_run IS NULL`
	}
	if filter.Verdict != "" {
		query += ` AND g.verdict = ?`
		args = append(args, filter.Verdict)
	}
	if !filter.AppliedBefore.IsZero() {
		query += ` AND g.applied_run IS NOT NULL AND r.started_at < ?`
		args = append(args, filter.AppliedBefore.UTC().Format(time.RFC3339))
	}
	query += ` ORDER BY g.signature`

	rows, err := l.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying candidate_group: %w", err)
	}
	var groups []Group
	for rows.Next() {
		var g Group
		var keeper, appliedAt sql.NullString
		var appliedRun sql.NullInt64
		if err := rows.Scan(&g.Signature, &g.Verdict, &g.Reason, &g.Reclaimable, &keeper,
			&appliedRun, &appliedAt); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("ledger: scanning candidate_group row: %w", err)
		}
		g.Keeper = keeper.String
		g.AppliedRun = appliedRun.Int64
		g.AppliedAt = appliedAt.String
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("ledger: reading candidate_group rows: %w", err)
	}
	_ = rows.Close()

	for i := range groups {
		sceneIDs, err := l.groupSceneIDs(ctx, groups[i].Signature)
		if err != nil {
			return nil, err
		}
		groups[i].SceneIDs = sceneIDs

		ev, err := l.groupEvidence(ctx, groups[i].Signature)
		if err != nil {
			return nil, err
		}
		groups[i].Evidence = ev

		steps, err := l.groupSteps(ctx, groups[i].Signature)
		if err != nil {
			return nil, err
		}
		groups[i].Steps = steps
	}
	return groups, nil
}

func (l *Ledger) groupSceneIDs(ctx context.Context, signature string) ([]string, error) {
	rows, err := l.db.QueryContext(ctx,
		`SELECT scene_id FROM candidate_scene WHERE signature = ? ORDER BY scene_id`, signature)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying candidate_scene for %s: %w", signature, err)
	}
	defer func() { _ = rows.Close() }()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("ledger: scanning candidate_scene row: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (l *Ledger) groupEvidence(ctx context.Context, signature string) ([]Evidence, error) {
	rows, err := l.db.QueryContext(ctx,
		`SELECT generator, kind, detail, value FROM candidate_evidence WHERE signature = ? ORDER BY rowid`, signature)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying candidate_evidence for %s: %w", signature, err)
	}
	defer func() { _ = rows.Close() }()

	var evs []Evidence
	for rows.Next() {
		var e Evidence
		var value sql.NullFloat64
		if err := rows.Scan(&e.Generator, &e.Kind, &e.Detail, &value); err != nil {
			return nil, fmt.Errorf("ledger: scanning candidate_evidence row: %w", err)
		}
		if value.Valid {
			v := value.Float64
			e.Value = &v
		}
		evs = append(evs, e)
	}
	return evs, rows.Err()
}

func (l *Ledger) groupSteps(ctx context.Context, signature string) ([]Step, error) {
	rows, err := l.db.QueryContext(ctx,
		`SELECT rule, outcome, detail FROM candidate_step WHERE signature = ? ORDER BY ord`, signature)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying candidate_step for %s: %w", signature, err)
	}
	defer func() { _ = rows.Close() }()

	var steps []Step
	for rows.Next() {
		var s Step
		if err := rows.Scan(&s.Rule, &s.Outcome, &s.Detail); err != nil {
			return nil, fmt.Errorf("ledger: scanning candidate_step row: %w", err)
		}
		steps = append(steps, s)
	}
	return steps, rows.Err()
}

// SetChoice records phase 3a's pick for signature: the keeper scene id and
// the steps that decided it. Reclaimable is recomputed from losers' primary
// file sizes and stored on the group, so status and groups reflect it; a loser
// already in quarantine is left out by the caller, being no new saving.
//
// Takes keeper/losers/steps rather than a keeper.Choice to avoid a ledger →
// keeper import cycle (keeper already imports ledger for Group/PrimaryFile).
func (l *Ledger) SetChoice(ctx context.Context, signature, keeper string, losers []string, steps []Step) error {
	reclaimable, err := l.sumPrimaryFileSizes(ctx, losers)
	if err != nil {
		return err
	}

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ledger: beginning SetChoice transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// An applied group's keeper and steps are what prune and undo read.
	var prior string
	if err := tx.QueryRowContext(ctx, `SELECT verdict FROM candidate_group WHERE signature = ?`, signature).Scan(&prior); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("ledger: reading verdict of %s: %w", signature, err)
	}
	if prior == VerdictQuarantined || prior == VerdictReclaimed {
		return fmt.Errorf("%w: %s is %s", ErrSettledGroup, signature, prior)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE candidate_group SET keeper = ?, reclaimable = ? WHERE signature = ?`,
		keeper, reclaimable, signature); err != nil {
		return fmt.Errorf("ledger: setting keeper for %s: %w", signature, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM candidate_step WHERE signature = ?`, signature); err != nil {
		return fmt.Errorf("ledger: clearing candidate_step for %s: %w", signature, err)
	}
	for i, s := range steps {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO candidate_step(signature, ord, rule, outcome, detail) VALUES(?, ?, ?, ?, ?)`,
			signature, i, s.Rule, s.Outcome, s.Detail); err != nil {
			return fmt.Errorf("ledger: adding candidate_step to %s: %w", signature, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("ledger: committing SetChoice: %w", err)
	}
	return nil
}

// SetOutcome records what an apply or prune run did to a group: its new
// verdict, and the run that did it.
//
// Unlike UpdateVerdict this keeps the keeper and steps through the change.
// quarantined and reclaimed are stages of acting on the plan, not a new
// judgement of the evidence: `prune` reads the keeper back to merge the
// losers into, and `undo` reads the steps to return the group to the verdict
// that plan was made under.
func (l *Ledger) SetOutcome(ctx context.Context, signature, verdict string, runID int64) error {
	_, err := l.db.ExecContext(ctx,
		`UPDATE candidate_group SET verdict = ?, applied_run = ? WHERE signature = ?`,
		verdict, nullIfZero(runID), signature)
	if err != nil {
		return fmt.Errorf("ledger: setting outcome %s for %s: %w", verdict, signature, err)
	}
	return nil
}

// UpdateVerdict is what evidence.Rejudge — and the operator's confirm and
// dismiss — use to move a group between verdicts after `scan` already found
// it: it replaces the group's verdict, reason and canonical_duration
// evidence, but leaves its scene membership and other evidence
// (shared_stash_id, duration_spread) untouched — unlike ReplaceGroups, which
// scan uses to rebuild the whole candidate set from scratch every run.
//
// A verdict that actually changes takes the keeper and its steps with it, in
// the same transaction — and so does a `partial` re-asserted on different
// canonical_duration rows (completeCopiesChanged). The choice was made under the old verdict's rules:
// `plan --verdict conflicted` picks on quality alone, and had the group then
// moved to `partial` with that keeper intact, `apply` would have kept the
// clip and quarantined the complete scene. Re-asserting the same verdict
// keeps the plan.
func (l *Ledger) UpdateVerdict(ctx context.Context, signature, verdict, reason string, evidence []Evidence) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ledger: beginning UpdateVerdict transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var prior string
	if err := tx.QueryRowContext(ctx, `SELECT verdict FROM candidate_group WHERE signature = ?`, signature).Scan(&prior); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("ledger: reading verdict of %s: %w", signature, err)
	}
	if prior == VerdictQuarantined || prior == VerdictReclaimed {
		return fmt.Errorf("%w: %s is %s", ErrSettledGroup, signature, prior)
	}

	stale, err := staleUnderUpdate(ctx, tx, signature, verdict, evidence)
	if err != nil {
		return err
	}
	if stale {
		if _, err := tx.ExecContext(ctx, `DELETE FROM candidate_step WHERE signature = ?`, signature); err != nil {
			return fmt.Errorf("ledger: clearing the stale choice for %s: %w", signature, err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE candidate_group SET
			keeper = CASE WHEN ?1 THEN NULL ELSE keeper END,
			verdict = ?2, reason = ?3
		 WHERE signature = ?4`,
		stale, verdict, reason, signature); err != nil {
		return fmt.Errorf("ledger: updating verdict for %s: %w", signature, err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM candidate_evidence WHERE signature = ? AND generator = 'canonical_duration'`,
		signature); err != nil {
		return fmt.Errorf("ledger: clearing canonical_duration evidence for %s: %w", signature, err)
	}
	for _, e := range evidence {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO candidate_evidence(signature, generator, kind, detail, value) VALUES(?, ?, ?, ?, ?)`,
			signature, e.Generator, e.Kind, e.Detail, nullableFloat(e.Value)); err != nil {
			return fmt.Errorf("ledger: adding canonical_duration evidence to %s: %w", signature, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("ledger: committing UpdateVerdict: %w", err)
	}
	return nil
}

// ClearChoice forgets the keeper planned for a group, so that apply waits for a
// new plan. A group apply or prune acted on keeps its keeper.
func (l *Ledger) ClearChoice(ctx context.Context, signature string) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ledger: beginning ClearChoice transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE candidate_group SET keeper = NULL WHERE signature = ? AND verdict NOT IN (`+terminalVerdictList+`)`, signature)
	if err != nil {
		return fmt.Errorf("ledger: clearing the choice for %s: %w", signature, err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM candidate_step WHERE signature = ?`, signature); err != nil {
		return fmt.Errorf("ledger: clearing the steps for %s: %w", signature, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("ledger: committing ClearChoice: %w", err)
	}
	return nil
}

// staleUnderUpdate is UpdateVerdict's half of staleChoice: the verdict is
// changing, or the group stays `partial` on different complete copies. It
// reads the group before anything is written, while the old verdict and the
// old evidence are still there to compare against.
func staleUnderUpdate(ctx context.Context, tx *sql.Tx, signature, verdict string, evidence []Evidence) (bool, error) {
	var prior string
	switch err := tx.QueryRowContext(ctx,
		`SELECT verdict FROM candidate_group WHERE signature = ?`, signature).Scan(&prior); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("ledger: reading candidate_group %s before its update: %w", signature, err)
	}
	if prior != verdict {
		return true, nil
	}

	stored, err := tx.PrepareContext(ctx, storedCanonicalEvidence)
	if err != nil {
		return false, fmt.Errorf("ledger: preparing the canonical_duration read for %s: %w", signature, err)
	}
	defer func() { _ = stored.Close() }()
	return completeCopiesChanged(ctx, stored, signature, verdict, evidence)
}

func (l *Ledger) sumPrimaryFileSizes(ctx context.Context, sceneIDs []string) (int64, error) {
	if len(sceneIDs) == 0 {
		return 0, nil
	}
	placeholders := make([]string, len(sceneIDs))
	args := make([]any, len(sceneIDs))
	for i, id := range sceneIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	// One live primary per scene: a gone row is a file already deleted or
	// moved off the scene, and counting it promises space that is not
	// there. The inner MAX(seen_run) is SQLite's bare-column rule — size
	// comes from the row holding the maximum — and settles a ledger synced
	// before UpsertScenes retired files, where a scene can still hold two.
	query := fmt.Sprintf(`SELECT COALESCE(SUM(size), 0) FROM (
			SELECT size, MAX(seen_run) FROM file
			WHERE is_primary = 1 AND gone_run IS NULL AND scene_id IN (%s)
			GROUP BY scene_id)`, strings.Join(placeholders, ","))
	var sum int64
	if err := l.db.QueryRowContext(ctx, query, args...).Scan(&sum); err != nil {
		return 0, fmt.Errorf("ledger: summing loser primary file sizes: %w", err)
	}
	return sum, nil
}

func nullableFloat(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

// StashIDCluster is one stash-box entry shared by more than one live scene.
type StashIDCluster struct {
	Endpoint string
	StashID  string
	Scenes   []ClusterScene
}

// ClusterScene is one scene in a StashIDCluster, with its primary file's
// identity and duration.
type ClusterScene struct {
	SceneID  string
	Oshash   string // empty when the primary file carries no oshash
	Duration float64
	Size     int64
}

// SharedStashIDs groups live scenes by (endpoint, stash_id) where more than
// one scene shares the pair — the stash_id generator's raw signal.
func (l *Ledger) SharedStashIDs(ctx context.Context) ([]StashIDCluster, error) {
	rows, err := l.db.QueryContext(ctx, `
		WITH live AS (
			SELECT ssi.endpoint, ssi.stash_id, ssi.scene_id
			FROM scene_stash_id ssi
			JOIN scene s ON s.id = ssi.scene_id AND s.gone_run IS NULL
		),
		dup AS (
			SELECT endpoint, stash_id FROM live GROUP BY endpoint, stash_id HAVING COUNT(*) > 1
		)
		SELECT live.endpoint, live.stash_id, live.scene_id, f.oshash, f.duration, f.size
		FROM live
		JOIN dup ON dup.endpoint = live.endpoint AND dup.stash_id = live.stash_id
		LEFT JOIN file f ON f.scene_id = live.scene_id AND f.is_primary = 1 AND f.gone_run IS NULL
		ORDER BY live.endpoint, live.stash_id, live.scene_id`)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying shared stash_ids: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var clusters []StashIDCluster
	idx := -1
	for rows.Next() {
		var endpoint, stashID, sceneID string
		var oshash sql.NullString
		var duration sql.NullFloat64
		var size sql.NullInt64
		if err := rows.Scan(&endpoint, &stashID, &sceneID, &oshash, &duration, &size); err != nil {
			return nil, fmt.Errorf("ledger: scanning shared stash_id row: %w", err)
		}
		if idx == -1 || clusters[idx].Endpoint != endpoint || clusters[idx].StashID != stashID {
			clusters = append(clusters, StashIDCluster{Endpoint: endpoint, StashID: stashID})
			idx = len(clusters) - 1
		}
		clusters[idx].Scenes = append(clusters[idx].Scenes, ClusterScene{
			SceneID: sceneID, Oshash: oshash.String, Duration: duration.Float64, Size: size.Int64,
		})
	}
	return clusters, rows.Err()
}

// PrimaryFile is a scene's primary file, as `groups` and `plan` formatting
// quote it and as internal/keeper scores it.
type PrimaryFile struct {
	Path       string
	Basename   string
	Size       int64
	Width      int
	Height     int
	Duration   float64
	VideoCodec string
	BitRate    int64
	// Oshash is empty when the file carries none — the evidence generators'
	// group-signature fallback ("scene:<id>") applies in that case.
	Oshash string
	Phash  string // hexadecimal, "" when Stash has none
	// Identified: the scene carries a stash_id.
	Identified bool
}

// PrimaryFiles returns the live primary file metadata for each of the given
// scene ids. A scene with no live primary file row is simply absent from the
// map — a caller about to act on a scene must treat that as "unknown", not
// as a zero-sized file.
func (l *Ledger) PrimaryFiles(ctx context.Context, sceneIDs []string) (map[string]PrimaryFile, error) {
	out := make(map[string]PrimaryFile, len(sceneIDs))
	if len(sceneIDs) == 0 {
		return out, nil
	}

	placeholders, args := inClause(sceneIDs)
	// Live rows only — a tombstoned primary describes a file the scene no
	// longer has, and the keeper rules would score it as if it did. Ordered
	// so that where a ledger from before UpsertScenes retired files still
	// holds two live primaries for a scene, the one seen last wins the map.
	query := fmt.Sprintf(`SELECT scene_id, path, basename, size, width, height, duration, video_codec, bit_rate, oshash, COALESCE(phash, ''),
			EXISTS (SELECT 1 FROM scene_stash_id s WHERE s.scene_id = file.scene_id) FROM file
		WHERE is_primary = 1 AND gone_run IS NULL AND scene_id IN (%s)
		ORDER BY seen_run, id`, placeholders)

	rows, err := l.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying primary files: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var sceneID string
		var pf PrimaryFile
		var oshash sql.NullString
		if err := rows.Scan(&sceneID, &pf.Path, &pf.Basename, &pf.Size, &pf.Width, &pf.Height,
			&pf.Duration, &pf.VideoCodec, &pf.BitRate, &oshash, &pf.Phash, &pf.Identified); err != nil {
			return nil, fmt.Errorf("ledger: scanning primary file row: %w", err)
		}
		pf.Oshash = oshash.String
		out[sceneID] = pf
	}
	return out, rows.Err()
}

// SceneStashIDs returns every live stash_id each of the given scenes
// carries — the raw material evidence generators use to detect a
// stash_id_conflict (differing ids for the same endpoint) without
// duplicating the stash_id generator's own clustering. StashIDRef is
// canonical.go's type; reused here rather than redeclared.
func (l *Ledger) SceneStashIDs(ctx context.Context, sceneIDs []string) (map[string][]StashIDRef, error) {
	out := make(map[string][]StashIDRef, len(sceneIDs))
	if len(sceneIDs) == 0 {
		return out, nil
	}

	placeholders, args := inClause(sceneIDs)
	query := fmt.Sprintf(`SELECT scene_id, endpoint, stash_id FROM scene_stash_id
		WHERE scene_id IN (%s) ORDER BY scene_id`, placeholders)

	rows, err := l.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying scene stash_ids: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var sceneID string
		var ref StashIDRef
		if err := rows.Scan(&sceneID, &ref.Endpoint, &ref.StashID); err != nil {
			return nil, fmt.Errorf("ledger: scanning scene stash_id row: %w", err)
		}
		out[sceneID] = append(out[sceneID], ref)
	}
	return out, rows.Err()
}
