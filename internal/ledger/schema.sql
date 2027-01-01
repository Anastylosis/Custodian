-- Custodian ledger schema.
--
-- A current, queryable mirror of Stash's scene library, plus run history,
-- operator decisions and the mutation log. Rows are never deleted here — a
-- scene or file missing from a full sync is tombstoned (gone_run set), not
-- removed, so the mutation log always has something to point at.

PRAGMA foreign_keys = ON;
PRAGMA journal_mode = WAL;

CREATE TABLE IF NOT EXISTS schema_version (
  version INTEGER PRIMARY KEY
);

-- Current state of every scene Custodian has ever seen, upserted by Stash id.
CREATE TABLE IF NOT EXISTS scene (
  id          TEXT PRIMARY KEY,
  title       TEXT NOT NULL DEFAULT '',
  code        TEXT NOT NULL DEFAULT '',
  date        TEXT NOT NULL DEFAULT '',
  studio_id   TEXT NOT NULL DEFAULT '',
  studio_name TEXT NOT NULL DEFAULT '',
  organized   INTEGER NOT NULL DEFAULT 0,
  rating100   INTEGER,
  play_count  INTEGER NOT NULL DEFAULT 0,
  updated_at  TEXT NOT NULL DEFAULT '',
  seen_run    INTEGER NOT NULL,
  gone_run    INTEGER
);

CREATE INDEX IF NOT EXISTS idx_scene_gone_run ON scene(gone_run);
CREATE INDEX IF NOT EXISTS idx_scene_updated_at ON scene(updated_at);

-- Child tables below are replaced wholesale on every upsert of their scene.
CREATE TABLE IF NOT EXISTS scene_performer (
  scene_id     TEXT NOT NULL REFERENCES scene(id) ON DELETE CASCADE,
  performer_id TEXT NOT NULL,
  name         TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_scene_performer_scene ON scene_performer(scene_id);

CREATE TABLE IF NOT EXISTS scene_tag (
  scene_id TEXT NOT NULL REFERENCES scene(id) ON DELETE CASCADE,
  tag_id   TEXT NOT NULL,
  name     TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_scene_tag_scene ON scene_tag(scene_id);

CREATE TABLE IF NOT EXISTS scene_url (
  scene_id TEXT NOT NULL REFERENCES scene(id) ON DELETE CASCADE,
  url      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_scene_url_scene ON scene_url(scene_id);

CREATE TABLE IF NOT EXISTS scene_stash_id (
  scene_id TEXT NOT NULL REFERENCES scene(id) ON DELETE CASCADE,
  endpoint TEXT NOT NULL,
  stash_id TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_scene_stash_id_scene ON scene_stash_id(scene_id);

-- One row per file Stash reports, keyed by Stash's own file id. Files
-- migrate between scenes on merge, so scene_id is not part of the key. A
-- file its scene no longer lists is tombstoned by that scene's next upsert,
-- with is_primary cleared, so a scene never holds two live primaries.
CREATE TABLE IF NOT EXISTS file (
  id          TEXT PRIMARY KEY,
  scene_id    TEXT NOT NULL REFERENCES scene(id) ON DELETE CASCADE,
  path        TEXT NOT NULL DEFAULT '',
  basename    TEXT NOT NULL DEFAULT '',
  size        INTEGER NOT NULL DEFAULT 0,
  mod_time    TEXT NOT NULL DEFAULT '',
  width       INTEGER NOT NULL DEFAULT 0,
  height      INTEGER NOT NULL DEFAULT 0,
  duration    REAL NOT NULL DEFAULT 0,
  video_codec TEXT NOT NULL DEFAULT '',
  audio_codec TEXT NOT NULL DEFAULT '',
  frame_rate  REAL NOT NULL DEFAULT 0,
  bit_rate    INTEGER NOT NULL DEFAULT 0,
  is_primary  INTEGER NOT NULL DEFAULT 0,
  oshash      TEXT,
  md5         TEXT,
  phash       TEXT,
  seen_run    INTEGER NOT NULL,
  gone_run    INTEGER
);

CREATE INDEX IF NOT EXISTS idx_file_scene ON file(scene_id);
CREATE INDEX IF NOT EXISTS idx_file_oshash ON file(oshash);
CREATE INDEX IF NOT EXISTS idx_file_phash ON file(phash);
CREATE INDEX IF NOT EXISTS idx_file_path ON file(path);
CREATE INDEX IF NOT EXISTS idx_file_gone_run ON file(gone_run);

-- History and audit only — never the source of a listing.
CREATE TABLE IF NOT EXISTS run (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  started_at    TEXT NOT NULL,
  finished_at   TEXT,
  kind          TEXT NOT NULL,             -- 'full' | 'incremental'
  since         TEXT,
  scenes_seen   INTEGER NOT NULL DEFAULT 0,
  files_seen    INTEGER NOT NULL DEFAULT 0,
  scenes_gone   INTEGER NOT NULL DEFAULT 0,
  stash_version TEXT NOT NULL DEFAULT '',
  notes         TEXT NOT NULL DEFAULT '',
  -- Sync runs only. NULL until the run finishes WITHOUT error; then the
  -- newest scene.updated_at it observed, in Stash's clock ('' if there was
  -- nothing to observe). The next incremental sync starts from the newest
  -- non-NULL one, so a failed sync never moves the mark.
  high_water    TEXT
);

-- Operator overrides, keyed by the set of file oshashes (falls back to
-- stash_id), never by scene id: scene ids die on merge and change on
-- rescan. evidence.Run reads them back on every scan; a negative one also
-- lives on as decision_pair rows.
CREATE TABLE IF NOT EXISTS decision (
  key        TEXT PRIMARY KEY,
  kind       TEXT NOT NULL,
  value      TEXT NOT NULL,
  keeper     TEXT,
  decided_at TEXT NOT NULL,
  notes      TEXT NOT NULL DEFAULT ''
);

-- The pairs a "not a duplicate" decision rules apart: every two members of
-- the group it was made on, each named as the group's signature names it (a
-- primary file's oshash, or scene:<id> where there is none), a < b. The
-- decision's own key stops matching the moment the group gains or loses a
-- member; these rows are how the ruling follows the two files into whatever
-- group they turn up in next. Owned by their decision: written with it,
-- removed with it.
CREATE TABLE IF NOT EXISTS decision_pair (
  a            TEXT NOT NULL,
  b            TEXT NOT NULL,
  decision_key TEXT NOT NULL,
  PRIMARY KEY(a, b, decision_key)
);

CREATE INDEX IF NOT EXISTS idx_decision_pair_key ON decision_pair(decision_key);

-- Every write Custodian made: what, when, from and to. A row is inserted
-- BEFORE the write is sent, with ok NULL, and stamped 1 or 0 once the server
-- answers — so a crash mid-way leaves a record of the attempt.
CREATE TABLE IF NOT EXISTS mutation_log (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id     INTEGER,
  at         TEXT NOT NULL,
  kind       TEXT NOT NULL,
  target     TEXT NOT NULL,
  from_value TEXT NOT NULL DEFAULT '',
  to_value   TEXT NOT NULL DEFAULT '',
  note       TEXT NOT NULL DEFAULT '',
  ok         INTEGER
);

-- Duplicate-candidate groups, replaced wholesale by each `scan` run. Keyed
-- by signature (sorted oshashes of member scenes' primary files, see
-- internal/evidence) so a group survives Stash scene-id churn; a group a
-- run doesn't see any more is tombstoned, not removed.
CREATE TABLE IF NOT EXISTS candidate_group (
  signature   TEXT PRIMARY KEY,
  verdict     TEXT NOT NULL,
  reason      TEXT NOT NULL DEFAULT '',
  reclaimable INTEGER NOT NULL DEFAULT 0,
  keeper      TEXT,
  applied_run INTEGER,
  seen_run    INTEGER NOT NULL,
  gone_run    INTEGER
);

CREATE INDEX IF NOT EXISTS idx_candidate_group_verdict ON candidate_group(verdict);
CREATE INDEX IF NOT EXISTS idx_candidate_group_gone_run ON candidate_group(gone_run);

-- Member scenes of a candidate_group, replaced wholesale with its group.
CREATE TABLE IF NOT EXISTS candidate_scene (
  signature TEXT NOT NULL REFERENCES candidate_group(signature) ON DELETE CASCADE,
  scene_id  TEXT NOT NULL,
  PRIMARY KEY(signature, scene_id)
);

CREATE INDEX IF NOT EXISTS idx_candidate_scene_scene ON candidate_scene(scene_id);

-- Evidence a generator found for a candidate_group, replaced wholesale with
-- its group.
CREATE TABLE IF NOT EXISTS candidate_evidence (
  signature TEXT NOT NULL REFERENCES candidate_group(signature) ON DELETE CASCADE,
  generator TEXT NOT NULL,
  kind      TEXT NOT NULL,
  detail    TEXT NOT NULL DEFAULT '',
  value     REAL
);

CREATE INDEX IF NOT EXISTS idx_candidate_evidence_signature ON candidate_evidence(signature);

-- One row per rule a keeper.Choose evaluated for a group, in order, so a
-- report can quote why a keeper won without re-running the rules.
CREATE TABLE IF NOT EXISTS candidate_step (
  signature TEXT NOT NULL REFERENCES candidate_group(signature) ON DELETE CASCADE,
  ord       INTEGER NOT NULL,
  rule      TEXT NOT NULL,
  outcome   TEXT NOT NULL,
  detail    TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(signature, ord)
);

-- A scene's true runtime as reported by an external authority — a
-- stash-box (scrapeMultiScenes) or an FSS catalogue — fetched by
-- `custodian canon` and consumed by evidence.Rejudge (REBUILD.md §4.2's
-- canonical_duration generator). Keyed so a scene can carry one row per
-- source per origin without clobbering another source's answer. Unlike the
-- tables above this is a cache: `canon` deletes a row its source no longer
-- gives, and nothing else refers to one.
CREATE TABLE IF NOT EXISTS canonical (
  scene_id    TEXT NOT NULL,
  source      TEXT NOT NULL,             -- 'stash-box' | 'fss'
  origin      TEXT NOT NULL,             -- endpoint URL or catalogue path
  duration    REAL NOT NULL,
  title       TEXT NOT NULL DEFAULT '',
  matched_by  TEXT NOT NULL DEFAULT '',
  release_date TEXT NOT NULL DEFAULT '',   -- the source's own release date
  richness    INTEGER NOT NULL DEFAULT 0,  -- how much metadata the entry carries
  -- What the row was fetched for: the scene's stash_id on origin (stash-box)
  -- or its title and date (fss). A row whose key no longer describes the
  -- scene, or that has none, is never read back — see Ledger.Canonicals.
  lookup_key  TEXT NOT NULL DEFAULT '',
  fetched_run INTEGER NOT NULL,
  PRIMARY KEY(scene_id, source, origin)
);

CREATE INDEX IF NOT EXISTS idx_canonical_scene ON canonical(scene_id);

-- A file found shorter than one answer, per (file, scene, source, origin,
-- accuser): the same bytes can be a cut of one scene and complete for another;
-- each answer accuses and acquits only for itself; accuser is the scene whose
-- answer it was (another copy's, in a group tied by a stash_id or the
-- operator), '' for a mark carried over from an older ledger, which no answer
-- lifts. file_key is the file's oshash, or scene:<id> without one. plan never
-- keeps a file with any row here.
CREATE TABLE IF NOT EXISTS cut_suspect (
  file_key TEXT NOT NULL,
  scene_id TEXT NOT NULL,
  source   TEXT NOT NULL DEFAULT '',
  origin   TEXT NOT NULL DEFAULT '',
  accuser  TEXT NOT NULL DEFAULT '',
  canon    REAL NOT NULL DEFAULT 0,
  detail   TEXT NOT NULL DEFAULT '',
  run_id   INTEGER,
  PRIMARY KEY (file_key, scene_id, source, origin, accuser)
);

-- Marks `groups complete` lifted, kept so `groups complete --undo` can put
-- back the ones no current answer would make again.
CREATE TABLE IF NOT EXISTS cut_lifted (
  file_key TEXT NOT NULL,
  scene_id TEXT NOT NULL,
  source   TEXT NOT NULL DEFAULT '',
  origin   TEXT NOT NULL DEFAULT '',
  accuser  TEXT NOT NULL DEFAULT '',
  canon    REAL NOT NULL DEFAULT 0,
  detail   TEXT NOT NULL DEFAULT '',
  run_id   INTEGER,
  PRIMARY KEY (file_key, scene_id, source, origin, accuser)
);

-- Subtitles `file` has yet to settle beside their video: written before the
-- video's moveFiles, cleared as each subtitle moves, and retried by every
-- later run beside wherever the file is then. suffix is what follows the
-- video's stem (".en.srt").
CREATE TABLE IF NOT EXISTS pending_sidecar (
  file_id TEXT NOT NULL,
  src     TEXT NOT NULL,
  suffix  TEXT NOT NULL DEFAULT '',
  note    TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (file_id, src)
);

-- The longest copy prune merged into a scene and deleted, carried through later
-- merges: a keeper is still held to a copy that no longer exists.
CREATE TABLE IF NOT EXISTS merged_length (
  scene_id TEXT PRIMARY KEY,
  duration REAL NOT NULL,
  run_id   INTEGER
);

-- Each loser file apply quarantined, per group: prune settles a group whose
-- losers are gone only when these files are gone too, and holds the keeper
-- to their durations.
CREATE TABLE IF NOT EXISTS applied_file (
  signature TEXT NOT NULL,
  scene_id  TEXT NOT NULL,
  file_id   TEXT NOT NULL,
  path      TEXT NOT NULL,
  duration  REAL NOT NULL DEFAULT 0,
  PRIMARY KEY (signature, file_id)
);

-- Upgrade steps begun but not finished, redone on the next open.
-- The server this ledger mirrors: Stash and Cove ids overlap, so a ledger is
-- never read against another server.
CREATE TABLE IF NOT EXISTS server_identity (
  id   INTEGER PRIMARY KEY CHECK (id = 1),
  kind TEXT NOT NULL,
  url  TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS upgrade_todo (
  name TEXT PRIMARY KEY
);

-- What a stash-box says about a linked scene, for `custodian audit` alone.
-- Kept apart from canonical, which decides what apply may quarantine.
-- found = 0: the box was asked and did not give the linked entry back; then
-- title is what it knows the file as instead, '' when nothing.
CREATE TABLE IF NOT EXISTS entry (
  scene_id    TEXT NOT NULL,
  endpoint    TEXT NOT NULL,
  entry_id    TEXT NOT NULL,             -- the scene's stash_id when it was asked
  found       INTEGER NOT NULL,
  title       TEXT NOT NULL DEFAULT '',
  date        TEXT NOT NULL DEFAULT '',
  duration    REAL NOT NULL DEFAULT 0,
  studio_id   TEXT NOT NULL DEFAULT '',  -- the studio's id on the stash-box
  studio      TEXT NOT NULL DEFAULT '',
  parent_id   TEXT NOT NULL DEFAULT '',  -- and its parent's
  parent      TEXT NOT NULL DEFAULT '',
  performers  TEXT NOT NULL DEFAULT '[]',
  lengths     TEXT NOT NULL DEFAULT '[]', -- of other people's copies, most submitted first
  asked_at    TEXT NOT NULL,
  PRIMARY KEY(scene_id, endpoint)
);

-- The last damage check of a file, for the size and date it had then.
CREATE TABLE IF NOT EXISTS file_check (
  file_id    TEXT NOT NULL,
  full       INTEGER NOT NULL,           -- 1: read through, 0: the header only
  size       INTEGER NOT NULL,
  mod_time   TEXT NOT NULL,
  result     TEXT NOT NULL,              -- ok | damaged | unknown
  detail     TEXT NOT NULL DEFAULT '',
  checked_at TEXT NOT NULL,
  PRIMARY KEY(file_id, full)
);

-- Audit findings the user has called right. facts is what both sides said
-- then: when that changes, the finding is back.
CREATE TABLE IF NOT EXISTS audit_ok (
  subject    TEXT NOT NULL,              -- the primary file's oshash, or scene:<id>
  name       TEXT NOT NULL,              -- the check
  facts      TEXT NOT NULL,
  label      TEXT NOT NULL DEFAULT '',
  decided_at TEXT NOT NULL,
  PRIMARY KEY(subject, name, facts)
);

-- What the stash-boxes say about everything linked to them, for `custodian
-- refresh`. base is the part of an answer the library was last made to agree
-- with: what it holds and the library no longer has, someone took off.
CREATE TABLE IF NOT EXISTS refresh (
  kind     TEXT NOT NULL,                -- video | performer | studio | tag
  item_id  TEXT NOT NULL,
  endpoint TEXT NOT NULL,
  entry_id TEXT NOT NULL,                -- the link when it was asked
  found    INTEGER NOT NULL,
  answer   TEXT NOT NULL,
  asked_at TEXT NOT NULL,
  base     TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(kind, item_id, endpoint)
);
