# Custodian User Manual

Custodian keeps one best copy of every scene in a Stash library. This manual
covers every command, the config file, the safety model, and the Stash
behaviours it is built around.

If you only read one thing, read [Safety model](#safety-model).

- [Install](#install)
- [First-time setup](#first-time-setup)
- [The chain](#the-chain)
- [Commands](#commands)
- [Configuration reference](#configuration-reference)
- [Safety model](#safety-model)
- [Reviewing in Stash](#reviewing-in-stash)
- [Sidecar files (subtitles)](#sidecar-files-subtitles)
- [Known Stash behaviours](#known-stash-behaviours)
- [Troubleshooting](#troubleshooting)

## Install

```sh
brew install anastylosis/tap/custodian     # macOS and Linux
yay -S custodian                           # Arch (AUR)
sudo dpkg -i custodian_*_amd64.deb         # Debian / Ubuntu
sudo rpm -i custodian-*.x86_64.rpm          # Fedora / RHEL
```

Or run the Docker image, `ghcr.io/anastylosis/custodian`, with `/config` and
`/data` mounted (see the README), download a binary from
[Releases](https://github.com/Anastylosis/Custodian/releases), or build:

```sh
go build -o custodian ./cmd/custodian
go install github.com/Anastylosis/Custodian/cmd/custodian@latest
```

The binary is self-contained: pure-Go SQLite, no cgo, no runtime dependencies.

## First-time setup

```sh
# 1. Write a config file.
custodian config init
# wrote default config to ~/.config/custodian/config.yaml

# 2. Point it at your Stash.
$EDITOR ~/.config/custodian/config.yaml
#   stash:
#     url: http://your-nas:9999

# 3. If your Stash has an API key, export it. It is never written to the
#    config file — only the name of the env var is.
export STASH_API_KEY=...

# 4. Check that everything Custodian needs is reachable.
custodian doctor
```

`custodian config path` prints which file is in use. Resolution order:
`--config`, then `./config.yaml` if it exists, then
`~/.config/custodian/config.yaml`.

The ledger — the SQLite mirror of your library — lives at
`./custodian.ledger.sqlite` if that file exists, otherwise
`~/.local/share/custodian/custodian.ledger.sqlite`. Every command takes
`--ledger` to override it. At 61k scenes the file is about 65 MB.

## The chain

```
sync → scan → canon → rejudge → plan → apply → prune
```

Each step reads what the last one wrote into the ledger. `canon` and `rejudge`
are optional and only matter for groups whose copies disagree on runtime.
`identify` is opt-in and off by default — it never runs unless you pass
`--via` — and feeds newly-identified scenes back through the chain above on
your next `sync`. `refresh` keeps the details of linked scenes up to date. `undo` reverses an `apply`. `file` and `captions` are
hygiene that rides along with the library rather than steps in the chain.

Running `custodian` with no arguments prints this list.

## Commands

### `custodian sync`

Mirrors Stash's scenes and files into the ledger.

Incremental by default: only scenes whose `updated_at` is newer than the
high-water mark are fetched. A first full sync of 61k scenes takes under a
minute; an incremental one that finds nothing takes milliseconds.

The mark is the newest `updated_at` a sync observed, in Stash's own clock,
and it belongs to the **last sync that completed** — it is stored on that
run, not read off the scene rows. Pages arrive sorted by path and are saved
one by one, so a sync that fails or is interrupted part-way keeps what it
fetched but has not seen the whole library; it never moves the mark, and the
next sync starts from the last one that did and says so (`previous:`). Each
incremental sync also asks from a little *before* the mark — by one minute,
plus however long the sync that set it took — so a scene edited while that
sync was still paging is fetched again rather than skipped. Expect the newest
few scenes to reappear in every incremental count.

When no completed sync has a mark to offer, a plain `sync` is a full one and
says why (`why full:`). That is the case for a new ledger, and once for a
ledger written before the mark was recorded: the old mark could already have
been pushed past scenes a failed sync never reached, so it is not trusted. A
mark without a time zone gets the same treatment, as Stash cannot compare it.

Incremental sync cannot see a scene that was deleted from Stash outright —
there is no `updated_at` event for "this row is gone". Run `--full`
periodically, and after any bulk deletion in Stash, so what vanished gets
tombstoned. Tombstoned rows are kept, never deleted, so the mutation log
keeps its referent.

Run `sync` — `--full` above all — while Stash is idle. Pages are fetched
sorted by path, over minutes on a large library, and a scan, clean or
generate task running meanwhile adds and removes rows under the paging: a
row removed ahead of the cursor pulls the next scene back over a page
boundary, where no later page returns it. So every sync adds its pages up
against the total Stash reported. If the distinct scenes that arrived are not
that total, or the total moved between pages, the sync keeps what it fetched
but **tombstones nothing** — "not seen" is not "gone" — does not move the
high-water mark, records why in the run's notes, and exits with an error
asking to be re-run when Stash is idle. The check cannot catch everything
(one scene removed and one added leave both numbers unchanged), which is the
other reason to pick a quiet moment.

A file that left a scene Stash still has — deleted, replaced, or reassigned
to another scene — is different: the scene itself changed, so any sync that
fetches it tombstones the files it no longer lists. `apply` skips a scene
whose recorded primary file has been tombstoned this way until `scan` has
looked at the library again.

A ledger belongs to one server. The first command that writes it records the
server's kind and address, and every later command refuses a config that
points at another one: Stash and Cove number their scenes independently, and
so do two Stash servers. If the same server has only moved to a new address,
`custodian sync --rebind-server` records the new one.

| Flag | Default | Meaning |
|---|---|---|
| `--full` | off | resync everything and tombstone what is gone |
| `--rebind-server` | off | the same server moved: record the address in the config |
| `--per-page N` | 500 | scenes fetched per page, at most 2000 |
| `--ledger PATH` | — | ledger file to use |

```
sync (incremental)
  since:    2026-08-28T08:49:28Z
  pages:    1
  scenes:   0
  files:    0
  gone:     0
  duration: 0s
```

### `custodian scan`

Runs the evidence generators against the ledger and judges each group.

Generators emit *evidence*, not verdicts. A group accumulates evidence from
all of them, and a policy reads the whole picture.

| Generator | Signal |
|---|---|
| `stash_id` | two scenes point at the same stash-box entry — near-proof of identity |
| `phash` | Stash's own `findDuplicateScenes`: perceptual distance plus duration delta |
| `multifile` | one scene holding several files whose fingerprints say they are the same bytes |
| `filename` | structured filenames agree after normalisation |
| `title_date` | title, date and studio agree; duration corroborates but never decides alone |

Titles are compared by their Latin letters and digits only, so a title with
none (Japanese, Cyrillic, or just "4K") counts as no title: `filename`,
`title_date` and the FSS runtime lookup never match on it. The comparison
also folds what stores do to a title when they relist a clip: a `Step-`
before a family word (`Mom`, `Step-Mom`, `stepMom` and `Step Mom` are one
title; `Mommy` stays apart from `Mom`), curly, straight and backtick
apostrophes, resolution and format tags (`[2160p]`, `(mp4)`), and a store's
item number in brackets (`[4549918]`, five digits or more, so a bracketed
part number or year stays). `title_date`, `filename` and the FSS lookup also
drop a leading `Name - ` (or `Name: `, `Name | `) when the name is the
scene's own performer or studio, or for an FSS row the row's own. Every generator
records a disagreeing stash-box id (two different ids on one endpoint), so a
group found by any of them can come out `rejected`.

Verdicts:

| Verdict | Meaning |
|---|---|
| `certain` | shared `stash_id`, runtimes agree within tolerance — safe to auto-decide |
| `conflicted` | shared `stash_id`, runtimes disagree — held for review, or for `canon` |
| `probable` | phash and duration close, metadata corroborating — review only, until a runtime on file for every scene matches every copy (see `rejudge`) |
| `partial` | one copy matches the canonical runtime, the other is materially shorter: a clip, a trailer, or one part of a split |
| `mistag` | neither copy matches canonical, one is *longer* than canonical, or the copies' canonical runtimes disagree with each other. The fix is metadata, not deletion |
| `rejected` | evidence contradicts — different `stash_id`s from the same endpoint. Kept visible: it is a candidate stash-box mis-tag |
| `dismissed` | you marked it not-a-duplicate |

Only `certain` and `partial` groups are planned and applied by default.

A scene's files are only called duplicates of each other when they are
provably the same bytes: the same md5 where Stash computed one
(`calculateMD5`), otherwise the same oshash and size, with every fingerprint
the two files share agreeing and at least one shared. Stash's own scan
attaches a re-detected file by hash, and those pass. A `sceneMerge` — in
Stash's UI, or `prune`'s when its delete failed afterwards — and
`sceneAssignFile` put any file on any scene, and those usually do not: they
are another encode, another cut, or another scene. Such a group is
`conflicted`, its reason names the two files and the fingerprints that
differ, `scan` counts it on its own line under `conflicted`, and nothing is
chosen: no rule here ranks different files of one scene, so neither `plan`
nor `apply` will touch it. Sort it out in Stash — split the scene, or delete
the file you do not want — and `sync`.

Among files that *are* the same bytes, the one kept is the filed one (by the
same test `plan`'s location rule uses — the organize template's base, never
a staging prefix, never `quarantine.dir`), then the one with a structured
basename, then one with a readable name (at least one real word, unlike a
hash, `1080p` or `IMG_0042`), then the lowest file id.

`partial` and `mistag` come from a canonical runtime, and `scan` reaches them
itself for every group whose scenes all have one on file: the generators'
verdict is then held against the canonicals exactly as `rejudge` would, under
the same trimmed threshold. The two commands share the judgement, so neither
undoes the other. Two *runtimes on file* agree only within `min(2%, 90s)`,
never wider than the trimmed line, or a copy matching one runtime would be a
cut of the other and the group would keep nothing; `--tolerance-*` below are
for comparing copies. `dismissed` groups are never judged this way, and a
`probable` group only as far as promoting it (see `rejudge`).

| Flag | Default | Meaning |
|---|---|---|
| `--generators LIST` | all five | comma-separated generators to run |
| `--tolerance-pct F` | 2 | duration tolerance as a percent of the longer runtime |
| `--tolerance-seconds F` | 120 | flat seconds cap on that tolerance |
| `--trimmed-pct F` | 5 | trimmed tolerance against a canonical runtime, as in `rejudge` |
| `--trimmed-seconds F` | 90 | flat seconds cap on that tolerance |
| `--ledger PATH` | — | ledger file to use |

"Durations agree" means within `min(pct, seconds)`. The default `min(2%, 120s)`
is stash-catalog-sync's empirically tested threshold. Loosening it to 10%
moves groups from `conflicted` to `certain` — on the reference library, 656
certain at the default versus 843 at 10% — which is a decision about how much
you trust a shared `stash_id` on its own.

Every generator but `phash` reads only the ledger. `phash` calls Stash live
(read-only); without stash.url it is skipped with a note, and when the
server does not answer the scan stops with nothing changed — a scan replaces
every group, so one run without phash would retire the groups it found.

### `custodian canon`

Fetches a scene's true runtime from an authority outside your library, so
`rejudge` can tell a trimmed copy from a clip from a mis-tag.

Two sources, both optional; configure whichever you have:

- **stash-box** — `scrapeMultiScenes` against a configured endpoint. On a
  30-scene sample against StashDB, 29 matched.
- **FSS** — an [FSS](https://github.com/Anastylosis/FSS) catalogue, read from
  its SQLite database and/or its JSON exports. Matching is exact-key on
  normalised title plus date, so its hit rate is lower but its answers are
  unambiguous. Only listings that carry a runtime take part. A title only one
  listing carries still needs that listing's date to agree when both are
  dated. The FSS database is opened read-only, a scene listed in both the
  database and an export counts once, and a database with no scenes or a
  JSON directory with no `*.json` file (a share not mounted) fails the run
  rather than reading as "no match".

  A creator often sells one clip on several stores, and relists it on one
  store with a newer date, so several listings share its title. They are
  settled in this order:

  1. **They agree on the runtime** → the shared runtime, `matched_by` `title,
     4 stores agree` (or `title, 2 listings agree` on one store). Agreeing
     means within `min(2%, 30s)` of each other. A store that lists whole
     minutes is read as a range of a minute either side, since such stores
     round both up and down; the runtime is then the median of the listings
     in seconds, or the middle of where the minute ranges meet when there are
     only those. At least one listing must be dated within a day of the
     scene (stores stamp one release in different time zones), or the scene
     undated: listings that agree but all date from another year are another
     release of the title.
  2. **Exactly one is dated the scene's day, or undated** → that listing
     (`title+date`).
  3. **Exactly one is dated the scene's very day** → that listing, even
     beside undated ones.
  4. Otherwise the scene is counted `ambiguous` and gets no runtime: listings
     that disagree are never averaged.

  A store lists whole minutes when every runtime in its export (or, in the
  database, under its studio URL) is a whole minute, five or more of them; by
  chance only one listing in sixty is. "Stores" are told apart by FSS's site
  id.

  A single whole-minute listing is still taken at its value: with nothing to
  compare it to, the minute it may be off by is inside the trimmed threshold
  for clips of twenty minutes or more (5% of the runtime), not for shorter
  ones.

One scene Stash no longer has does not fail a stash-box lookup: that chunk is
asked for scene by scene and the missing one left out, keeping whatever answer
it had stored. A run that fails anyway
keeps the answers it already had.

| Flag | Default | Meaning |
|---|---|---|
| `--source NAME` | all configured | `stash-box`, `fss`, or empty for every source |
| `--endpoint URL` | `sources.stash_box_endpoint` | which stash-box to ask |
| `--fss-db PATH` | `sources.fss.db` | FSS's SQLite database |
| `--fss-json DIR` | `sources.fss.json_dir` | directory of FSS's `*.json` exports |
| `--verdict NAME` | `conflicted,rejected,quarantined,probable` | which groups' scenes need a runtime |
| `--limit N` | 0 | cap how many scenes are looked up |
| `--refresh` | off | ask again about scenes that already have a good answer |

`canon` only fetches and stores. `rejudge` is what acts on the results.

**An answer belongs to the id it was fetched for.** Every stored runtime
records what it was looked up by: for a stash-box, the `stash_id` the scene
carried on that endpoint at the time; for FSS, the scene's title and date.
Custodian never judges a scene against an answer it cannot tie to the scene
as it is *now*. Correct a `stash_id` in Stash (or retitle a scene FSS
matched) and `sync`, and the old answer stops counting at once — `scan` and
`rejudge` treat the scene as having no canonical and leave its group alone, or
send it back to review if it was `partial` or `mistag` on the strength of that
answer — and the next plain `canon` asks again, for the new id. No `--refresh`
needed.

When a source is asked about a scene and has no match, whatever that source
said about the scene before is removed (`removed N` in the report): an entry
that was withdrawn, or a link you deleted, should not leave its runtime
behind. `--refresh` extends the question to scenes whose answers still look
fine, which is how a runtime the stash-box has since corrected gets noticed.
Another source's answer is never touched while it still describes the scene.
One that no longer does and that none of this run's sources gave again —
filed under an endpoint or catalogue path you have since removed — is retired
(`retired N` in the report) by a plain `canon` that ran every configured
source, unchanged by flags. Only answers of a kind this run asked are
retired: with no stash-box configured, or several and none chosen in
`sources.stash_box_endpoint`, stash-box answers are kept, and their scenes
stay waiting for a refetch until a stash-box is asked.

Answers stored by a custodian from before this rule carry no such record.
They are treated as unknown, not trusted. After upgrading, `scan` and
`rejudge` send every `partial` and `mistag` group back to review and clear its
plan, and both hold a group that would be `certain` as `conflicted` while one
of its scenes still has such an answer. A plain
`canon` asks again for every scene holding one, whatever its group's verdict.
The order is:

```
custodian canon
custodian rejudge
custodian plan
```

To see how many answers are waiting, on the ledger:
`SELECT COUNT(*) FROM canonical WHERE lookup_key = ''`.

```
canon
  stash-box:https://stash-box.example/graphql looked up 30, matched 29, unmatched 1, ambiguous 0, removed 0
```

### `custodian identify`

**Not run by default, and never guesses which route you want** — REBUILD.md
§0's decision: Custodian does not identify scenes unless asked, and it never
sets `stash_ids` itself. `--via` is required.

> Matches are not proof of identity — stash-box fingerprint matching in
> particular has false positives. Nothing is written without `--commit`.

- **`--via url`** — scenes carrying a URL (e.g. from FSS) and no `stash_id`
  are asked, through Stash's own URL scraper, what that page says. Empty
  `title`/`code`/`date`/`details`/`director` fields are filled from the
  answer (never overwritten); a stash-box id in the answer is handed to
  Stash's own `metadataIdentify`, restricted to that one scene. That needs a
  stash-box to name as its source: `--endpoint`, `sources.stash_box_endpoint`,
  or the server's only one — `--commit` refuses up front without one. A job
  Stash ends other than finished is reported as failed.
- **`--via stash-box`** — scenes with no `stash_id` are pre-screened with
  `scrapeMultiScenes`: only a scene with exactly one candidate whose
  duration matches within the trimmed tolerance (5%/90s) is handed to
  `metadataIdentify`; everything else is held and listed as such.

Neither route ever calls `sceneUpdate` with `stash_ids` — the identity
decision stays Stash's own job. After a commit, `identify` re-syncs the
ledger and reports how many scenes gained a `stash_id`.

| Flag | Default | Meaning |
|---|---|---|
| `--via NAME` | — (required) | `url` or `stash-box` |
| `--endpoint URL` | `sources.stash_box_endpoint` | stash-box to scrape (`--via stash-box`) |
| `--limit N` | 0 | cap how many scenes are considered |
| `--commit` | off | actually write to Stash |
| `--yes` | off | skip the interactive YES prompt (still needs `--commit`) |
| `--ledger PATH` | — | ledger file to use |

### `custodian refresh`

Keeps your library in step with the stash-boxes it is linked to, such as StashDB or
ThePornDB: when somebody corrects a date, renames a tag or adds a performer there, it
comes over. What is missing in your library is made. **Dry run by default.**

```sh
custodian refresh                                # ask, and show what would change
custodian refresh --commit                       # do it, after a typed YES
custodian refresh 1234 1240                      # only these videos
custodian refresh --what tags,tag-details        # only tags
custodian refresh --genders female               # only add and update women
custodian undo --run 61                          # take a run back
```

**Whose word counts.** It remembers what each stash-box said the last time, so it can
tell who changed something since:

| Since the last time | What happens |
|---|---|
| changed on the box | it comes over |
| changed by you | yours stays |
| changed on both sides | yours stays, and the report says so |
| a tag, performer, alias or URL added on the box | added |
| one the box took off | taken off, unless another box still lists it |
| one you took off | stays off |
| one you added | stays |
| empty on the box | nothing: an empty answer never clears anything |

The first time there is nothing to remember. It then only fills in what is empty and
adds what is missing, and lists what is different: `--differences` shows all of it. Where the
box is right after all, say so with `--overwrite`, for example `--overwrite date,title`.

**What it covers.** `--what` takes any of these; the ones in bold are on by default.

| | |
|---|---|
| of videos | **`title`**, **`date`**, **`details`**, **`studio`**, **`performers`**, **`tags`**, `code`, `director`, `urls` |
| of what they refer to | **`performer-details`**, **`studio-details`**, **`tag-details`**: names, aliases, birthdates, descriptions, parent studios and so on, and a picture where there is none |

Only what is linked to a stash-box is looked at: videos by their link, and performers, studios and
tags by theirs. Use [`identify`](#custodian-identify) to link videos first.

**What is made.** A performer, studio or tag your library doesn't have is made with its
details, picture and link, and a studio with its parent. `--create tags` makes only tags,
`--create none` nothing; what is left out is then listed. Before making one it looks for
it by link, by name and by alias, so it doesn't make a second "Blonde Hair". A name two of
your performers share is left to you.

**Only some performers.** Say whom you want in the config, once for `refresh` and `audit`:

```yaml
performers:
  genders: [female, transgender_female]   # only these, or
  not_genders: [male]                     # everybody but these (this is the default)
```

The genders are `male`, `female`, `transgender_male`, `transgender_female`, `intersex`,
`non_binary` and `unknown`, for those with none stated. `genders` wins when both are
set. `--genders` and `--not-genders` do the same for one run, and `--genders all` takes
everybody. The others are left alone altogether: not added to videos, not taken off, not updated.

**Several stash-boxes.** All the server has are asked, in its order, and each field comes from
the first that has something in it: the title, and the list of tags or performers too.
`--endpoint` picks some, by name or address, the most trusted first:
`--endpoint StashDB,ThePornDB`. A tag the first one takes off stays while another lists it.

**How long it takes.** About half a second for every performer, studio, tag and
video, so the first run over a large library takes hours. The answers are kept
in the ledger, also by a dry run, and are good for a day (`--max-age`). Stop it
with Ctrl-C whenever you like, or give it a time, such as `--for 2h`: the next run
goes on from there. What it hasn't asked about yet stays as it is.

**On Cove.** Cove passes on fewer details than Stash. For performers that are already
there it follows the name, disambiguation, gender, birthdate, country, aliases and
URLs, and for studios the name, aliases, URLs and parent. A new performer gets
all Cove has.

Video covers and the order of tags (their parents) are never touched.

#### Once a month by itself

Run it by hand until a dry run has nothing surprising left. Then let the computer do it,
with a limit on how much one run may change:

```yaml
commands:
  refresh:
    max_changes: 500      # change nothing when more than this would
    for: 6h
```

*cron* (Linux, macOS), at 3:00 on the first of the month:

```cron
STASH_API_KEY=your-key
0 3 1 * * /usr/local/bin/custodian refresh --commit --yes >> $HOME/custodian-refresh.log 2>&1
```

*systemd*, which also catches up when the computer was off:

```ini
# ~/.config/systemd/user/custodian-refresh.service
[Service]
Type=oneshot
# Holds STASH_API_KEY=your-key, readable only by you.
EnvironmentFile=%h/.config/custodian/env
ExecStart=/usr/local/bin/custodian refresh --commit --yes

# ~/.config/systemd/user/custodian-refresh.timer
[Timer]
OnCalendar=monthly
Persistent=true

[Install]
WantedBy=timers.target
```

```sh
systemctl --user enable --now custodian-refresh.timer
loginctl enable-linger                     # also when you are not logged in
journalctl --user -u custodian-refresh     # what it did
```

*Windows* Task Scheduler, in a command prompt. Set the key for your user first, with
`setx STASH_API_KEY your-key`:

```bat
schtasks /Create /TN "Custodian refresh" /SC MONTHLY /D 1 /ST 03:00 /TR "C:\Tools\custodian.exe refresh --commit --yes"
```

`custodian log` lists every change, and `custodian undo --run` takes a run back: fields
go back to what they were unless somebody has changed them since, and what the run made
goes if nothing uses it. Pictures stay.

| Flag | Default | Meaning |
|---|---|---|
| `--what` | see above | what to keep in step, comma-separated, or `all` |
| `--create` | `performers,studios,tags` | what to make when it is missing, or `none` |
| `--genders` | `performers.genders` | only performers of these genders, or `all` |
| `--not-genders` | `performers.not_genders` | all performers but these |
| `--endpoint` | all | the stash-boxes to go by, the most trusted first |
| `--skip-tags` | | tags never to add or take off |
| `--overwrite` | | where the box is right even if you changed it |
| `--max-age` | `24h` | go by answers up to this old; `0s` asks about everything again |
| `--for` | | stop asking after this long |
| `--limit` | `20` | how many entries to print; `0` prints all |
| `--differences` | off | list what differs and stays |
| `--max-changes` | | change nothing when more entries than this would change |
| `--json` | off | print the plan as JSON, and change nothing |
| `--commit` | off | make the changes |
| `--yes` | off | skip the typed `YES` |

### `custodian rejudge`

Re-classifies every live `conflicted`, `certain` and `rejected` group — and
every `partial` and `mistag` an earlier judgement left — whose scenes all have
a canonical runtime and that something besides a title, a filename or a
picture ties together: a shared `stash_id`, a `stash_id` conflict the endpoint
settles, or your `groups confirm`. FSS matches by title, so a title or
filename group gets the same answer on every scene: it is never made
`partial` or `mistag` on it, and if an older custodian made it `certain`,
`partial` or `mistag` on those answers, it goes back to `conflicted` with its
plan cleared. A `probable` group is the one exception, below. Otherwise:

- every scene matches canonical → `certain`
- one matches and the rest are materially shorter → `partial`
- any scene is *longer* than canonical, or sources disagree → `mistag`
- the scenes' canonical runtimes disagree *with each other* → `mistag`

That last rule comes first. Each scene is measured against its own canonical,
and different scenes can have different ones — FSS answers per title, each
stash-box endpoint has its own entry, a filename group shares no `stash_id` at
all. A 600 s scene matching a 600 s entry beside a 1,200 s scene matching a
1,200 s entry is two scenes, each catalogued correctly, not a `certain` pair;
and one of them falling short of its own unrelated runtime does not make it
the other's clip. Two scenes with an answer from the same source and endpoint
are compared on it, as one runtime told twice within `min(2%, 90s)` — the
rule for two stash-box entries, not the trimmed threshold: a file can lose an
intro, an authority's runtime cannot. Two scenes with no source in common are
compared across sources at the trimmed threshold, the line two sources may
differ by on one scene. The reason names both scenes and both runtimes.

**A `probable` group is promoted to `certain`** when every scene in it has a
runtime on file (stash-box or FSS), every copy matches its runtime within the
trimmed threshold, and the scenes' runtimes agree with each other by the
rule above. phash, `filename` and `title_date` find a `probable` group and its
copies already run alike; what usually makes such a pair two things is one
being a longer or shorter cut, and a runtime every copy matches rules that
out. Its reason, which `plan` prints as `promoted from probable:`, names the
runtimes it stood on — `every copy matches the runtime on file: fss 1521s
(title, 4 stores agree)` — and `rejudge` counts it on its own line. Anything
less leaves it `probable`: a scene with no runtime, a copy off its runtime,
runtimes that disagree, or an answer waiting to be fetched again. It is never
made `partial` or `mistag` this way. When the runtimes stop vouching for it —
withdrawn, gone stale, or a copy that no longer matches — it goes back to
`probable` and its plan is cleared. A group you dismissed stays dismissed.
`canon` asks about `probable` groups' scenes by default for this.

A group you confirmed stays a duplicate, but its canonicals still keep a cut
from winning: a copy shorter than its canonical beside a complete one makes the
group `partial`; a short copy with none complete, or beside a longer one, goes
to `conflicted` for review. Disagreeing runtimes alone never make it `mistag`.

Each scene is classified against every runtime on file for it, and the worst
answer counts: two sources may differ by the trimmed line, and a file judged
only against the more lenient one could be a cut of the other.

A copy within the *trimmed* threshold of canonical — a cut intro or outro —
counts as the same scene and competes on quality. Beyond it, completeness wins
outright: a 1080p copy at half the runtime loses to a complete 720p one.

A `rejected` group — two scenes under *different* `stash_id`s of one
endpoint — is only judged at all when the stash-box's own answers show its
two entries are one scene, which takes every one of:

- both entries carry a runtime, and the runtimes agree within `min(2%, 90s)`;
- the titles are not numbered as different scenes of one release — `Scene
  #03` against `Scene #04`, `Pt. 2` against `Pt. 3`, `Part II` against `Part
  III`, `S01E02` against `S01E03`, `Vol. 3` against `Vol. 4`, or a bare
  `Some Title 2` against `Some Title 3`. A number on one side only says
  nothing;
- something positively ties the entries together: their titles are
  equivalent (case, punctuation, apostrophes, a `Step-` prefix, a plural — a
  provable class, never a fuzzy ratio; an empty title matches nothing), **or**
  the endpoint gives both the same full release date and Stash files both
  scenes under the same studio.

Agreeing runtimes alone settle nothing: a phash group's files already run
within `scan.duration_diff_seconds` of each other, so every such group would
pass. When the scenes disagree on more than one endpoint, every endpoint has
to settle this way or the rejection stands. A re-release under another title
and another date therefore stays `rejected`; if you know the two are one
scene, `groups confirm` says so. A settled group names, per endpoint, the
entry that reads as the original — the earliest release date, or the richer
entry when the dates tie — and what tied the two together.

| Flag | Default | Meaning |
|---|---|---|
| `--trimmed-pct F` | 5 | trimmed tolerance as a percent of canonical |
| `--trimmed-seconds F` | 90 | flat seconds cap on that tolerance |

A group is only judged when every scene in it has a live primary file with a
duration. One whose file has left the ledger — deleted, or moved to another
scene since the last `sync` — is left exactly as it was and counted on its own
line: a missing file is not a short one, and must not make its scene the clip
of a `partial`. Run `sync` and `scan` to bring the group up to date.

`scan` makes this same judgement with whatever canonicals are on file when it
runs. `rejudge` is how runtimes `canon` fetched since, or a different
threshold, reach the groups without a rescan — including the ones already
`partial` or `mistag`, which move again if the answer changed. A `partial`
that stays `partial` with a different complete copy loses its keeper, like any
changed verdict.

A `partial` or `mistag` whose canonical runtimes no longer count — a
`stash_id` corrected in Stash, an answer a source withdrew, a stash-box that
no longer says two entries are one scene — has nothing left under it. It goes
back to `conflicted` (or to `rejected`, when that is what `scan` had made of
it) and is counted on its own line, rather than staying plannable. A `canon`
that fetches every scene's answer again and a `rejudge` judge it again; so
does `groups confirm`.

Whatever a group's verdict, **a file any judgement found shorter than its
canonical runtime is never the copy kept**. The mark is on the file itself,
so it survives rescans, rejudges, answers going stale or withdrawn, a new
copy joining the group, and every `groups` ruling: `plan` leaves the file out
of the keeper choice (and chooses none if no other copy is left), and `apply`
and `prune` refuse a stored keeper that has been marked since. `scan`,
`rejudge`, `plan`, `apply` and `prune` all measure every file in a group
against each runtime on file for its scene, however far the group itself
could be judged, always at the default trimmed line — and, in a group `plan`
can act on (`certain`, `partial`, quarantined), against every other copy's
runtimes too, so a copy with no runtime of its own is still measured. Such a
mark is only lifted by the copy whose runtime made it, never by the marked
copy's own answer. Dry runs
do this as well: it writes the marks to the ledger, nothing to Stash. Each answer marks for itself: a file short
of a stash-box entry stays marked until that entry, answering again, shows it
complete — never because the entry went away, because another source is more
lenient, or because of a looser `--trimmed-*` on the command line. A marked file can still
be quarantined as a loser. Marks carried over from before this rule name no
endpoint and are never lifted automatically. `status` counts the marks, and
those whose answer is no longer on file; if you have checked such a file and
the runtime is what is wrong, `custodian groups complete <scene-id>` lifts the
mark and keeps it off that file. It needs the file's oshash, so it cannot cover
a later file; `--undo` withdraws it and puts back the marks it lifted. A file
Stash never probed (no duration) is marked against any runtime on file, and
is not kept while another copy has a duration; copies with no duration are
never called alike, so such a group is `conflicted` at scan.

One rule decides whether a copy can be kept, in `plan` and again in `apply`
and `prune` against every copy as Stash has it now:

- A copy within the trimmed line of every runtime on file is whole. It
  competes on quality whatever the other copies run, so a 4K copy that
  matches the runtime beats a longer 480p one.
- With no runtime on file, or when `groups complete` lifted a copy's runtime
  check, it must not be shorter than another copy at the trimmed line. That
  includes the longest copy `prune` already merged into any of the group's
  scenes, so a copy deleted in an earlier group still counts. Where runtimes
  on file vouched for the keeper, that length is held at the longest
  runtime: a copy's extra credits do not outweigh the keeper later.
  `groups complete` does not lift this.
- A keeper with no duration is never kept. While copies are being compared,
  a copy with no duration holds the group until Stash probes it.

A scene's byte-equal twin (a multifile group) and a group of scenes holding
that scene are applied one at a time: `apply` holds either while the other
is unsettled. A multifile group whose quarantined twin is gone, or whose
scene another group merged away, is settled by `prune`, naming any twin
still in quarantine.

A copy already in quarantine is settled and `scan` no longer groups it. When
another copy of the same scene turns up later, it is judged against the one that
was kept, without waiting for `prune`. A copy that is moved back counts again.

A scene can sit in two groups (it carries two endpoints' stash_ids). Groups
sharing two or more scenes decide the same copies: `plan` lets the larger
one choose and gives the other no keeper (rule `overlap`); a group already
decided by another unsettled one — applied, or planned under another
`--verdict` — waits for it the same way. `apply`
quarantines a scene only when it is not the keeper of another unsettled
group, so groups sharing one scene are applied one at a time. When `prune`
finds every loser already gone (a delete Stash finished though the client
gave up, or a merge done by hand) it settles the group, sending nothing — a
loser gone while others remain is accounted for the same way before the rest
are merged (the keeper stays held to the length of the primary file the
group compared; one whose file lives on under another scene holds the group;
`undo` then brings that file out of quarantine and releases it) —
but only when every file `apply` quarantined for it is gone from Stash too; a
loser file Stash re-homed under another scene is named and the group held. `plan` refuses
`--verdict quarantined` and `reclaimed`, and leaves such groups alone under
any other filter: their keepers are what `prune` and `undo` read.

Read-only against Stash: `rejudge` only reads and writes the ledger.

### `custodian plan`

Chooses the keeper in every group and reports why.

"Best copy" is decided pairwise, in this order, and a difference below a
rule's threshold is a tie that falls through to the next rule. A copy you named
with `groups confirm --keep` is kept before any of them, unless it is shorter
than another copy or already in quarantine: then no keeper is chosen, and `plan`
says why.

1. **completeness** — a `partial` copy never competes on quality at all
2. **resolution tier** — 1080-tier beats 720-tier; 1920×1080 and 1920×1088 tie
3. **bitrate**, above a significance threshold
4. **codec preference** — `prores`, then `av1`, `hevc`, `h264`, `vp9`, `vp8`,
   then the legacy ladder down to `mpeg1video` and `mjpeg`; an unlisted codec
   ranks below every listed one. Because this rule only fires once tier and
   bitrate have tied, it decides between two copies at the *same* bitrate,
   where the legacy codec is the worse picture
5. **file size**, above a threshold
6. **filed location** — the file already under the organize template's base
7. **identified** — the copy whose scene carries a `stash_id`
8. **older scene id** — the terminal tiebreak

Metadata richness is otherwise not a rule: `apply` unions the losers'
metadata onto the keeper first, so the richer copy loses nothing by losing. A
file's name and folder do not follow, which is why the identified copy, as a rule
the named and filed one, wins a tie.

A copy whose file sits inside the quarantine directory is never the keeper,
whatever its quality; a group with every copy there gets none. `apply` and
`prune` refuse a stored keeper found there, and `apply` will not move a loser
that is already there: move such a file into the library, sync, and run
`plan` again — a plan made while it was in quarantine left it out.

```
group 002fb8ae959b… (certain)
  keeper: 73419 · 4K · 25.6 Mbps · 6.44 GiB · 2025-09-11_Some.Performer-…_4k.mp4
  loser:  77765 · 1080p · 12.3 Mbps · 3.10 GiB · 2025-09-11_Some.Performer-…_1080p.mp4
  tier: 4K vs 1080p → 73419 wins
  reclaimable: 3.10 GiB
```

Before the groups, `plan` says what `apply` will do besides quarantining,
when there is any:

```
apply will also:
mistag:     would add _custodian_mistag to 33 scenes in 16 groups — their metadata to review, no file moves
stash_ids:  would drop 1, where a group joined two entries of one stash-box — a duplicate entry there, worth reporting upstream:
  group 16a6ea6e8b6a… https://stash-box.example/graphql: keeps 0b1c…, drops 7d2e…
```

The `mistag` line counts every live `mistag` group, whatever `--verdict` is
planned: `apply` tags them all, unless it is given signatures or `--no-mistag`. The `stash_ids` line lists the ids the planned
unions drop: a scene holds one id per stash-box, so when a group joined two
scenes carrying different ones (a `rejected` group the stash-box settled, or
one you confirmed) one of them is dropped. Where `rejudge` settled which entry is
the original, the keeper gets that one, whichever copy had it. Otherwise it keeps
its own. Both ids are shown so the duplicate entry can be reported to the stash-box.

A copy's link that looks wrong is not passed on: `plan` and `apply` list it as
`would drop 1 that look wrong`. That is when the linked scene, as `canon` or
`audit --lookup` last heard from the stash-box, is of another length than the kept
file, by the limits `rejudge` uses, and so are most copies of it. A file marked with
`groups complete` gets the link all the same.

The last line before `reclaimable` names the rule that actually decided it, in
its own terms — not a rule name and a shrug. On the reference library's 656
certain groups: tier decided 302, bitrate 228, codec 12, size 1, location 19,
and the terminal scene-id tiebreak 94.

| Flag | Default | Meaning |
|---|---|---|
| `--verdict NAME` | `certain` | which verdict to plan: `certain`, `conflicted`, `dismissed`, `partial` |
| `--limit N` | 0 | cap how many groups are planned |
| `--json` | off | emit the planned groups as JSON |

`plan` never calls Stash and never touches a file.

A group with a scene that has no live primary file in the ledger gets no
keeper at all — its one step reads `primary_file: scene N has no live primary
file → no keeper` — and `apply` skips it with "no keeper stored". A copy nobody
could look at is neither the best one nor a loser.

A keeper belongs to the verdict it was chosen under. Whenever a group's verdict
changes — `rejudge` moving it to `partial`, a `confirm` or `dismiss`, or a
`scan` that judges it differently from last time — its keeper and steps are
cleared, and `apply` skips it with "no keeper stored" until `plan` has run
again. A `scan` that leaves the verdict where it was keeps the plan.

`scan` judges against the canonical runtimes on file the same way `rejudge`
does, so a group `rejudge` moved to `partial` is still `partial` after the
next `scan`, with its plan, as long as the runtimes behind it have not
changed. Run `rejudge` after `canon`; run `plan` after either.

### `custodian apply`

Acts on the plan. **Dry run by default.**

1. Downloads a **verified** database backup and refuses to continue without
   one. The manifest is kept beside it.
2. Unions each loser's metadata onto the keeper via `sceneUpdate`: lists,
   groups included, are joined, empty fields filled, and custom fields added
   where the keeper has none by that name. The keeper is complete from this
   point.
3. Tags every loser `_custodian_quarantine`, moves its file into the
   quarantine directory with `moveFiles`, and moves its subtitles after it.

Scenes in a `mistag` group are tagged `_custodian_mistag` instead, and nothing
is moved: the fix there is metadata, not deletion.

A subtitle move that fails — the quarantine folder not writable by the
account custodian reaches the library with, say — does not stop the group:
the video has moved already. The line is marked `FAILED` with the error, and
the totals end with a `SIDECARS FAILED: N of M` line, also kept in the run's
notes in `custodian log`. The subtitles are then still beside where the
videos were; `undo` finds them there, or in quarantine if you move them
after the videos yourself. Folder ownership and permissions are the
server's to get right, not custodian's.

The report opens with those two side effects, before the first group: how
many scenes in how many `mistag` groups get the tag, and every `stash_id` the
unions drop, with the one kept beside it — the same lines `plan` leads with,
from what Stash holds now.

Nothing is deleted. The loser scene stays in Stash carrying its tag.

The ledger can be hours old, so `apply` re-reads every scene of a group from
Stash first and **skips the group, with the reason,** rather than act on
something it did not judge:

- a scene is gone, has no file, or its primary file is no longer at the path
  the ledger recorded;
- the primary files' oshashes are no longer the ones the group's signature
  was built from — a file replaced in place keeps its path and is a
  different video.
- the stored keeper is not one of the group's scenes, or — in a `partial`
  group — is not one of the copies whose runtime matches the canonical one.
  Everything that is not the keeper is quarantined, so `apply` does not take
  the keeper on trust: run `plan` again.
- a loser's file is already inside the quarantine directory and this ledger did
  not put it there (`scan` leaves out copies it did). `apply` never
  moves a file a second time — the move it logs is where `undo` takes the
  file back to — so run `custodian undo <signature>` first.
- the keeper or a loser is a loser in another `quarantined` group. This goes
  by the ledger, not the path, so a changed `quarantine_dir` cannot turn the
  old quarantine into library: prune or undo that group first.
- the copy to keep sits in the quarantine directory, or in an earlier one that
  still holds a file an `apply` moved there (a scene Stash re-created there
  after an outage). `plan` and `scan` rank those folders as quarantine too, so
  a re-plan picks another copy; a folder emptied by `undo` or by hand is
  released.
- the keeper's scene also holds a longer file than its primary (a hand merge
  in Stash): make that file the primary, or move it to a scene of its own.
  `prune` refuses the same, rather than delete that file as a leftover.

A skipped group says what to re-run (`sync`, then `scan`).

**A group that stops part-way.** A group goes on record as `quarantined`,
under the run that is working on it, with its **first** write rather than its
last. If a later write fails — the second loser's `moveFiles` is refused,
Stash goes away — the report marks the group failed and says so, and the group
is still one `custodian undo <signature>` (or `undo --run N`) finds: it
reverses as much as was done, after which `apply` takes the group again,
whole. Until then `prune` leaves it alone and says that `apply` did not finish
it. `<backup-name>.changes.json` lists such a group with `"incomplete": true`.

**Ctrl-C** (or a `SIGTERM`) stops `apply`, `prune`, `undo` and `file`
*between* writes: the write in flight finishes and is logged, a video that has moved
still gets its subtitles, nothing is sent after that, and the report of what
was done is printed as usual. An interrupted group is a group that stopped
part-way, as above. A second Ctrl-C kills custodian outright; the write then
in flight shows as `PENDING` in `custodian log`.

```
=== custodian apply (DRY RUN) ===
quarantine: /data/_quarantine
tag:        _custodian_quarantine
backup:     would download a verified backup to ~/.local/share/custodian/backups first

group 009feb303cf8… keeper 78859
  union:   would sceneUpdate scene 78859: tag_ids
  loser 50753 (174.55 MiB)
    tag:     would add
    move:    /data/Some Performer/2014-04-19_Some.Performer-Afternoon.Tease_480p.mp4 → /data/_quarantine/…
  reclaimable: 174.55 MiB

would quarantine: 3 groups, 3.85 GiB reclaimable once pruned
skipped:    0 groups
failed:     0 groups

DRY RUN — nothing was sent to Stash, nothing moved on disk, and the
mutation log is untouched. Re-run with --commit to act on this plan.
```

| Flag | Default | Meaning |
|---|---|---|
| `--commit` | off | actually write to Stash and move files |
| `--yes` | off | skip the interactive YES prompt (still needs `--commit`) |
| `--quarantine-dir PATH` | `quarantine.dir` | where losers' files go, in the server's path notation |
| `--backup-dir PATH` | `quarantine.backup_dir` | where the verified backup is written |
| `--limit N` | 0 | cap how many groups are quarantined from, scene and multifile groups together; held groups do not count; mistag tagging is capped at N on its own |
| `--no-mistag` | off | leave the `mistag` groups untagged |

`custodian apply <signature>...` acts on the groups named and nothing else. It
refuses one it could not act on, such as a group with no keeper yet, and says
what to run first.

The quarantine directory is flat, so a loser keeps its own filename there only
while no other file in it has the same name **without the extension**,
compared without case: `clip.mkv` arriving beside `clip.mp4` becomes
`clip_<scene id>.mkv` (`_<file id>` for a copy within one scene, and `_2`,
`_3`… after that if needed). Subtitles are matched to a video by that stem,
and two videos sharing one would each read the other's captions as their own.
Names are checked against everything the mutation log ever moved into
quarantine and every file the ledger shows there, not only this run. The
original path is in the log, and `undo` restores it exactly.

A commit run also writes `<backup-name>.changes.json` beside its backup: per
group, the keeper's pre-union field values, each loser's original path, the
sidecars moved, and the tag added.

On Cove, see [`apply`, `prune` and `undo` on Cove](#apply-prune-and-undo-on-cove)
for what differs: the backup stays on the Cove server, and files keep their
names.

### `custodian prune`

The only irreversible step, and it runs on nothing that was not first
quarantined and logged. **Dry run by default.** Before it acts it measures
every grouped file against the runtimes on file, quarantined groups included,
so a keeper found shorter since `apply` is refused; run `canon` first to fetch
runtimes that have appeared since. A keeper whose file in Stash is no longer
the one the group was judged on is refused too: run `sync` and `scan`.

`prune --commit` also needs to see the library: before deleting a group's
losers it confirms the keeper's file is on disk, because Stash keeps listing
a file deleted behind its back until a Clean, and those losers would then be
the only copies left. On Stash that means `sidecars.access` set to `local`,
`ssh` or `stash` (the custodian-fs plugin); without it the commit run refuses
before it starts, and a dry run says so. Cove checks its own disk.

For every group `apply` quarantined more than `--age` ago, whose losers still
carry the quarantine tag:

1. take a verified database backup;
2. `sceneMerge` the losers into the keeper, which carries their play history;
3. `deleteFiles` their videos from disk;
4. settle their subtitles: one the keeper does not have follows it, one the
   keeper already has is deleted with the video it belonged to.

A loser someone un-tagged in Stash has been rescued, and its whole group is
left alone. So is a group `apply` did not finish (a loser was never tagged, or
its move failed, even if Stash finished the move after Custodian gave up) —
undo it and apply it again — and a group whose keeper no longer has a file in
Stash, or, with sidecar access on, whose keeper's file is not on disk — or, for
a scene that held several copies of one file, whose kept copy is gone: what
sits in quarantine may then be the last copy, and `prune` says so instead of
deleting it.

`prune` deletes by file id, so it holds every file to what `apply` logged and
to what Stash says today. The tag is not the whole check: a loser's file must
be the one the applying run logged a move for, and must still sit inside the
quarantine directory. A loser that was put back in the library by hand, or
that holds a different file now, is reported and its group left alone — undo
the group, or un-tag the scene, to settle it. For a scene that held several
copies of one file the same two checks apply to each copy, and each must also
still carry the same fingerprints (md5 where Stash has one, oshash and size
otherwise) as the copy the scene keeps. `apply` makes the same fingerprint comparison before it
quarantines them. A file that fails holds its whole group, and the report says
which file and why. If you ran `apply` with `--quarantine-dir`, pass the same
value to `prune`.

Step 4 is why `prune` is the right way to remove a quarantine. Stash does not
index subtitles as files, so `deleteFiles` cannot see them: deleting the
losers from Stash's own UI, or deleting the quarantine directory by hand,
removes the videos and strands every caption that travelled with them. Some
of those are the only copy — the loser was the subtitled one and the keeper
never had a caption at all — and once its video is gone nothing can match an
orphaned subtitle back to a scene with any confidence. `prune` decides each
one while both paths are still known, and the dry run shows the split before
anything is removed.

| Flag | Default | Meaning |
|---|---|---|
| `--age D` | `30d` | how long a quarantine must have sat |
| `--commit` | off | actually merge and delete |
| `--yes` | off | skip the interactive YES prompt |
| `--quarantine-dir PATH` | `quarantine.dir` | the directory `apply` quarantined into; nothing outside it is deleted |
| `--backup-dir PATH` | `quarantine.backup_dir` | where the verified backup is written |
| `--limit N` | 0 | cap how many groups are acted on; held groups do not count |
| `--submit-fingerprints` | off | tell the stash-box about the copies before they are deleted |

`--submit-fingerprints` is a favour to the next person with one of those files: a
copy is often another encode, whose fingerprints the stash-box does not have, and
after the delete nobody can send them. They go out between the merge and the
delete, for every stash-box the keeper is linked on, **under the account your media
server uses there**. A link is used only when its runtime is known (`canon`, or
`audit --lookup`) and agrees with the keeper and every copy; the report says which
were not, and why. When the stash-box refuses or cannot be reached, the copies are
not deleted: that group stays `quarantined` for the next `prune`, and no further
group is touched in that run.

An interrupt (Ctrl-C) stops `prune` between groups, never between a group's
merge and its delete.

`sceneMerge` cannot be taken back, so every check and the look at the library
for subtitles happen before it, and nothing but `deleteFiles` comes after. If
that delete fails all the same — a timeout, Stash refusing — the loser scenes
are gone and their files hang off the keeper, still inside quarantine; the
report says so and the group stays `quarantined`. The next `prune` finishes
the job without a second merge: it deletes a file the keeper holds only when
`apply` logged that file id for this group, the file is inside the quarantine
directory, the keeper's own file is not, and the log holds Custodian's own
merge of the vanished loser into this keeper. A loser merged or deleted by
hand carries no such record, and its file is reported, not deleted.

`prune` is not undoable. Its verified backup is its reversal.

On Cove, see [`apply`, `prune` and `undo` on Cove](#apply-prune-and-undo-on-cove)
for what differs: the backup stays on the Cove server, and files keep their
names.

### `custodian undo`

Reverses what `apply` did to one group — or, with `--run`, to every group one
apply invocation quarantined — by reading what it wrote to the mutation log.
With `--run` it also takes back a run of [`audit fix`](#audit-fix) or
[`refresh`](#custodian-refresh).
**Dry run by default.**

1. Remove the quarantine tag from each loser.
2. Move each loser's file back to its recorded original path, refusing if a
   different file now occupies it, and move its subtitles with it.
3. Restore the keeper's recorded pre-union field values, skipping any field
   someone has changed since the apply rather than overwriting it.
   Custom fields are taken one by one: those the union added come off, the
   keeper's own stay.

A loser whose original path is taken, or whose tag will not come off, is left
in quarantine, still tagged, exactly as `apply` left it. While any loser of a
group, or its subtitles, could not be restored the keeper keeps what the union
gave it and the group stays `quarantined`; fix the cause and run the same
`undo` again.

Subtitles are looked for in both places, not taken from the log: whatever
sits beside the video in quarantine goes back with it, including one you
moved there by hand after `apply` failed to; one beside where the video goes
back (a move into quarantine that failed) is left where it is and named in
the report. A video already back home — moved by hand — still gets the
subtitles it left in quarantine, unless another video now sits where it was
there: those subtitles are that video's. A subtitle move that fails is marked
`FAILED` on its line and counted under the report's totals.

A group is not undone while such a subtitle, or a quarantine folder that could
not be read, is left: the video is home, but the group counts as failed, stays
`quarantined` (`prune` leaves it alone) and its keeper is not restored yet. Fix
the cause, or move the subtitles by hand, and run the same `undo` again: it
fetches what is still there and finishes. With `sidecars.access: off` it
finishes without them. A subtitle left on purpose, such as one whose name is
already taken beside the video, does not hold the group; the totals count it.

`undo` works from the rows the log actually holds, so a group `apply` stopped
part-way through is reversed as far as it was done: a loser `apply` never
reached is left alone, one it tagged and could not move is only un-tagged, and
the keeper's fields are restored from whatever union was logged.

A file goes back to the **earliest** place the log shows it came from, across
every run that moved it into quarantine since it was last undone, and never
into the quarantine directory itself: if the log knows no origin outside it,
the restore is refused, before the tag comes off, and the group stays
`quarantined`. If you ran `apply` with `--quarantine-dir`, pass the same value
to `undo`.

`undo` never adds anything. Only a group in the `quarantined` verdict can be
undone; `prune` has already merged and deleted a `reclaimed` one. The one
exception is for ledgers written by an older custodian, which did not record
a group that stopped part-way: a `certain` or `partial` group with no applying
run, whose losers the log shows tagged and never un-tagged, can be undone **by
signature**, and keeps its verdict.

| Flag | Default | Meaning |
|---|---|---|
| `--run N` | — | undo every group apply run `N` put on record, instead of naming a signature |
| `--commit` | off | actually reverse the quarantine |
| `--yes` | off | skip the interactive YES prompt (still needs `--commit`) |
| `--quarantine-dir PATH` | `quarantine.dir` | the directory `apply` quarantined into; nothing is restored into it |

```sh
custodian undo 009feb303cf8            # one group, by signature
custodian undo --run 14                # everything one apply run quarantined
custodian undo --run 14 --commit
```

On Cove, see [`apply`, `prune` and `undo` on Cove](#apply-prune-and-undo-on-cove)
for what differs: the backup stays on the Cove server, and files keep their
names.

### `custodian adopt`

Takes over what an earlier ledger quarantined, for a library that moved to
another server, such as from Stash to Cove. The new ledger knows nothing of those
files, so without this `prune` never removes them and `undo` cannot put them
back. **Dry run by default.**

```
custodian sync
custodian adopt /path/to/the/earlier/custodian.ledger.sqlite
custodian adopt /path/to/the/earlier/custodian.ledger.sqlite --commit
```

The ids of the two servers differ, so a file is recognised by its oshash and
size. Only records are copied: the server and the files are not touched, and the
earlier ledger is only read. The quarantine keeps its date, so `prune --age`
counts from the day the files were moved, and `prune` makes all its usual checks.

A group is left out, with the reason, when:

- a file is no longer in the quarantine directory, or two files match it;
- its scene does not carry the quarantine tag (someone rescued it, or the tag
  was not imported);
- the copy that was kept is not in the library, outside quarantine: the files
  may be the last copies;
- `apply` did not finish it, a file has no oshash, or its files are copies
  inside one scene.

After a takeover, `undo` moves files back to the path the earlier server had for
them. What `apply` had added to the keeper's metadata stays.

| Flag | Default | Meaning |
|---|---|---|
| `--commit` | off | write the records into the ledger |
| `--quarantine-dir PATH` | `quarantine.dir` | the quarantine directory, as this server names it |
| `--ledger PATH` | — | ledger file to use |

### `custodian file`

Moves and renames files so the library has a consistent directory structure,
computed from a template and the scene's metadata.

Video moves go through Stash's `moveFiles`; sidecars travel with them.
Scenes that are the losing side of a quarantined or partial duplicate group
are skipped — they are about to leave the library.

A target already taken — by another scene's file, the scene's own other
file, or another scene filed in the same run — is a conflict, and that file
stays where it is. Paths are compared ignoring case, since on SMB and Windows
shares `Ann/Pool.Day.mp4` and `ann/pool.day.mp4` are the same file: a file
whose target differs from where it is only in case is already correct, and
two videos may not share one name stem in a folder (`.mp4` beside `.wmv`),
since every subtitle name would be shared too.

| Flag | Default | Meaning |
|---|---|---|
| `--commit` | off | actually move files |
| `--yes` | off | bypass the interactive YES prompt |
| `--limit N` | 0 | cap how many scenes are considered |

Scenes missing any of `organize.required_fields` (performer and date by
default) are left where they are — and so is a scene where a required field
is *present*, names a folder in the template, and sanitises away to nothing
(`not fileable: performer is empty after sanitising`), rather than filing it a
level up in the tree with that folder component silently missing. The same
holds for any folder the rendered template loses, through whichever
placeholder (`{performers}`, `{year}`), and for a filename left with nothing
before its extension. A performer or studio name in a
non-Latin script is such a case by default; set `organize.unicode_names` to
keep it (see [`organize`](#organize)). Characters illegal on Windows/SMB
shares, and symbols such as emoji, are stripped either way.

`file --commit` records each file's new path in the ledger as soon as Stash
has moved it. Its subtitles are noted as pending before the video moves, and
cleared as each one follows; one that cannot move (a permission, a share gone
for a moment) stays pending, and every later `file` run — with `--commit`,
even one with no video to move, after a `YES` — brings it beside wherever its
video is then. It waits while the video is not at the ledger's path with the
ledger's size (a share not mounted, a file moved since: run `custodian sync`),
and while the subtitle's folder lists nothing. One that has vanished from a
folder that still lists files, or whose place beside the video is taken, is
reported and dropped, as is one whose file has left the library. The dry run
lists what is pending. A folder deleted for good cannot be told from a share
not mounted, so its subtitle stays pending, and the note says so:
`custodian file --forget-pending <path> --commit` (after a `YES`; repeat the
flag for more) stops tracking the subtitles named, as the note names them;
the files are not touched. A `--commit` with nothing else to do asks for
`YES` only when a pending subtitle can be brought or settled.

Commands that may write the ledger take a run lock (`<ledger>.lock` beside
it — beside the real file, when the ledger path is a symlink), so a second
custodian run against the same ledger is refused until the first finishes;
`status`, `log`, `doctor` (except `--generate-phashes --commit`) and `groups`
(listing and `review`) only read and take none: they leave an upgrade's seeding to the
next locked run (`status` says when one is pending), and open a ledger they
cannot write — another user's, or one in a read-only folder or mount —
read-only, reading its WAL too, without leaving files beside it. Such a copy
must already be at this build's schema; one with a WAL but no `-shm` file is
refused, since it cannot be read without writing one. The OS releases
the lock if a run dies.
`doctor --generate-phashes --commit` holds it while it waits on Stash's
job, which can take hours: other runs are refused until it finishes.

A file the ledger still has at an old path but that already sits at its
target under exactly that name (and size, where both are known), and no other
file the ledger knows is there — moved outside custodian, or by an older
build — is counted as `already at target` rather than missing, its path is
recorded, and any subtitles beside the old path are brought. A file of that
name but another size is reported as such, and does not count toward the
stop. Anything less than an exact match is reported as missing. On the reference library, a full dry run over 61,217 scenes takes
under a second and reports 1,040 to move, 528 to rename, 26,914 already
filed, 31,980 with no usable metadata, and 755 conflicts — target paths two
scenes both want, which you should inspect before any commit.

### `custodian captions`

Matches loose subtitle files — ones that were never named after their video —
back to scenes, and moves them into place.

```sh
custodian captions scan  --dir /data/webm
custodian captions scan  --dir ~/Downloads/Subs --json report.json
custodian captions apply --dir /data/webm --commit
```

`--dir` can point anywhere. A directory that exists on this machine is read
locally; otherwise it is treated as a path on the library backend and
translated through `sidecars.path_map`. Subtitles and library can be on
different machines: apply streams each file across and removes the original,
landing on a temporary name first so a half-written subtitle is never indexed
as a valid caption.

| Flag | Default | Meaning |
|---|---|---|
| `--dir PATH` | — | folder holding the subtitles |
| `--recursive` | on | descend into subdirectories |
| `--candidates N` | 3 | how many candidates to show per subtitle (`scan`) |
| `--json PATH` | — | also write the full result to this file (`scan`) |
| `--include-likely` | off | also move LIKELY matches, not just CONFIRMED (`apply`) |
| `--commit` | off | actually move files (`apply`) |

#### How matching works

Filenames alone are not enough. These are real pairs:

```
StudioHandleXXX_Mommy-and-Son-Nesting-Season+(transcribed+on+25-Jul-2024).srt
  → 2023-05-23_Some.Performer-stepMommy.and.stepSon.Nesting.Season_1080p.mp4

thehousenextdoor2024 - The Reluctant Dog Sitter - Compressed.srt
  → The-Reluctant-Pet-Sitter-Part-1.mp4
```

Independent signals are combined:

| Signal | Weight | Notes |
|---|---|---|
| Studio / JAV code | +60 | `VENU-765`, `RCTD-590` — near-decisive when present |
| Exact filename | +100 | the subtitle is already named after the video |
| Name similarity | +0…70 | scene **title** and **filename** scored separately, better wins |
| **Runtime** | +0…45, −30 | the subtitle's last cue against the scene duration |
| Matching date | +25 | `YYYY-MM-DD` in the filename against the scene date |
| Creator agreement | +20 | narrows the field; never decides on its own |

**Title and filename are compared independently.** Libraries carry the
identifying information in one place or the other: in a measured 61k-scene
library 52% of scenes had no title at all and relied entirely on a structured
filename, while a stash-box-tagged library is the reverse — good titles beside
filenames like `1080p.wmv`. Scoring a merged blob served neither. The report
says which won: `title 100%` or `filename 57%`.

**Creator names come from your own library.** Performer and studio names plus
their aliases are fetched from Stash and squashed into handles, split out of
name similarity so two unrelated clips by one creator do not look alike.
Nothing is hard-coded, so it stays correct as the library grows.

**Runtime is what makes this trustworthy.** Two scenes can share a title, a
performer and a studio, but not a length:

```
Nurse+River+Soothes+the+Aching+Patient+WM+(transcribed…).srt   10:52
  → #55739  Nurse River Soothes the Aching Patient   10:54   +2s     ✓
    #75175  Nurse River Soothes the Aching Patient   33:49   +1377s  ✗
```

Names were a dead tie; runtime was not. A subtitle running *past* the end of a
video counts as evidence against the pairing, though a few seconds of overrun
is tolerated — the measurement takes the maximum timestamp, which includes cue
end times.

#### Verdicts

| Verdict | Meaning | `captions apply` |
|---|---|---|
| `CONFIRMED` | name and runtime agree, no rival close | moved |
| `LIKELY` | good evidence, weaker on one axis | moved only with `--include-likely` |
| `AMBIGUOUS` | several candidates too close to separate | left alone |
| `UNMATCHED` | nothing credible in the library | left alone |

The gap to the runner-up matters as much as the absolute score: a high score
with a near-tie is exactly where an automatic choice would be wrong, so it is
reported as `AMBIGUOUS` for you to settle.

Each moved file is named `<video-stem>.<lang>.srt`, and the language is
detected from the subtitle's **own text**, not its filename. Script detection
handles CJK, Hangul and Cyrillic; Latin-script languages are separated by
function-word frequency. A subtitle whose language cannot be determined is
left alone rather than guessed at — a wrong caption tag is worse than none.
So is one whose own name says another language than its text, and a `forced`
one, which holds only some of the lines and would take the full subtitle's place.

Stash only reads `srt` and `vtt` captions. Other formats in
`sidecars.extensions` are still moved so they travel with their video, but
Stash will not display them.

### `custodian groups`

Lists duplicate-candidate groups from the last scan, with the evidence.

```
group 00558d6a4f3a… (conflicted)
  reason: 2454.06s vs 2672.64s
  scenes:
    67994 · 40m54s · 1.99 GiB · 2016-10-20_Lauren.Phillips-…_1080p_1.mp4
    9904 · 44m33s · 3.78 GiB · 2016-10-20_Lauren.Phillips-…_1080p.mp4
  reclaimable: 1.99 GiB
```

| Flag | Default | Meaning |
|---|---|---|
| `--verdict NAME` | all | filter to one verdict |
| `--limit N` | 0 | cap how many groups are printed |
| `--json` | off | emit as JSON |

Three subcommands overrule the policy:

```sh
custodian groups dismiss 00558d6a4f3a --reason "different scenes, same title"
custodian groups dismiss 00558d6a4f3a --only 103
custodian groups confirm 0039ef80a339 --reason "same runtime, 9x size gap"
custodian groups confirm 0039ef80a339 --keep 9904
custodian groups confirm 7c1d20e4b9aa --only 101,102 --keep 101
custodian groups restore 00558d6a4f3a
```

`dismiss` and `confirm` refuse a group `apply` has quarantined: run
`custodian undo <signature>` first, then rule on it. A reclaimed group has
nothing left to rule on.

`dismiss` records the decision against the group's **file hashes**, not its
scene ids — scene ids die on a merge and change on a rescan, so a decision
keyed on one would not survive the thing it was made about. Every `scan`
re-reads these decisions and re-dismisses the group it rebuilds.

A dismissal is also kept **pair by pair**. A group's signature is its whole
membership, and a new copy arriving — the normal workload — changes it; the
two files you told apart would otherwise be judged from scratch inside the
larger group. So any group holding two files a dismissal ruled apart is
`dismissed` as well, whatever the rest of its evidence says and even if that
group was itself confirmed: at once for groups already listed (`dismiss`
reports how many), and by the `scan` that finds it otherwise. Its reason names
the decision it comes from. The group is dismissed whole, not split: which of
the two a third copy belongs with is what nobody has looked at yet. Dismissals
recorded by an older custodian are converted the first time the ledger is
opened, and the live groups they reach are dismissed then.

`dismiss --only <scene id>,<scene id>...` says which scenes do not belong, when the
others may be copies of each other. Those scenes are ruled apart from the others,
and nothing else is: the next `scan` lists the others as a group of their own,
judged on its own evidence, and does the same with the dismissed ones if there are
several. Run on a group you have dismissed already, it narrows that ruling. When a
further copy joins the group, the whole is dismissed until you say where that one
belongs.

`confirm` is its mirror, for the other half of a review: it moves a group to
`certain`, where `plan` chooses a keeper and `apply` quarantines the losers.
Without it a group the generators left in `conflicted` or `probable` has no
route through the chain, since `apply` acts only on `certain` and `partial`.
It refuses a group holding a single scene, which has no keeper to choose, and
one holding two files an earlier dismissal ruled apart — `restore` that
dismissal first. A confirmation covers exactly the files it was made on: once
a copy joins or leaves, the new group is judged on its own evidence.

`--keep <scene id>` names the copy to keep, instead of the one `plan` would
choose. It is remembered by file, so it survives a rescan that changes scene ids.

`--only <scene id>,<scene id>...` confirms part of a group: those scenes are the
same video, the others are not. The whole group is dismissed, and the next `scan`
lists the part as a group of its own, which `plan` and `apply` then treat like any
other. The scenes left out are ruled apart from every scene in the part, but not
from each other.

`restore` clears either decision, and the keeper planned from it, so the group is
judged again on the next scan — and, for a dismissal, every group it had reached. Run it on the group
the decision was made on; a group dismissed for another group's pair has no
decision of its own, and the refusal names the signature to restore instead.

The signature argument accepts the truncated prefix `groups` prints, ellipsis
and all, as long as it is unique; an ambiguous prefix is refused rather than
guessed at.

#### `custodian groups compare`

Says whether the copies in a group look like the same footage:

```sh
custodian groups compare                     # every group left to judge
custodian groups compare 0039ef80a339
```

```
group 0039ef80a339… (probable)
  101 and 102: same footage
  101 and 103: same footage, one runs longer — 103 has 15m1s more: a longer cut, or another video joined on
  102 and 103: no shared footage found
```

It reads the sheets of small frames your media server makes for its seek bar
(sprites) and looks for a run of moments both videos show in the same order. An
intro, a different cut or another resolution does not hide that, as it does from a
phash. In a group of more than four scenes each is compared with the first only.

It is a hint: it changes nothing, and no verdict follows from it. A mirrored,
cropped or very dark copy can look like another video, and the frames are many
seconds apart, so a small cut goes unseen. Where the server has no sprites for a
scene it says so; have the server generate them.

| Flag | Default | Meaning |
|---|---|---|
| `--verdict NAMES` | `probable,conflicted,mistag,rejected` | comma-separated verdicts to compare |

#### `custodian groups review`

An optional web page for the groups you have to judge by eye:

```sh
custodian groups review                      # prints the address to open
custodian groups review --verdict probable --port 8077
```

It shows each group's scenes side by side with cover, runtime, picture,
bitrate and size, a link to each scene on your media server, and the
`confirm` and `dismiss` commands for the group, with one per scene to keep that
copy and, where there are more than two, one to dismiss it alone. Below them are frames of the same moments in each copy, with what
`groups compare` says of them. The page changes nothing and
takes no run lock: run the command in a terminal and reload, and the next
group takes its place. A scene the server has no cover for shows an empty
frame. The commands carry the `--ledger` and `--config` you gave to `review`, so
they can be pasted as they are. Ctrl-C stops the page.

| Flag | Default | Meaning |
|---|---|---|
| `--verdict NAMES` | `probable,conflicted` | comma-separated verdicts to show |
| `--limit N` | 50 | cap how many groups are on the page (0 = all) |
| `--port N` | 0 | port to serve on (0 = any free one) |

The page listens on `127.0.0.1` only and has no login, so anyone with an
account on this machine can open it while it runs. Custodian fetches the
covers itself: your API key or password never reaches the browser. From
another machine, use an SSH tunnel with a fixed `--port`
(`ssh -L 8077:127.0.0.1:8077 host`). In the Docker image it needs
`--network host`, since the container's own `127.0.0.1` is not reachable from
outside.

### `custodian audit`

Reports details and files that look wrong. It changes nothing: not on the server,
not on disk, not on a stash-box. It doesn't say who is right either, because
stash-boxes are wrong too. To correct what it found, see [`audit fix`](#audit-fix).

```sh
custodian sync
custodian audit                          # everything that can be checked now
custodian audit --lookup                 # first ask the stash-box about linked videos
custodian audit --files                  # first check the files for damage
custodian audit --check length,studio    # only these checks
custodian audit --performer "Jane Eyre"  # only their videos
custodian audit --json                   # every finding
```

| Check | Reports |
|---|---|
| `damaged` | files that are cut short, empty, gone from the disk, or otherwise broken |
| `link` | the stash-box knows the file as another scene than the linked one |
| `length` | none of the video's files is near the length of the linked scene: a wrong link, or a cut copy. Another cut that at least three others have is left out, unless it is under three quarters or over four thirds of the entry |
| `studio` | another studio than the linked scene has. A studio and its parent count as the same |
| `performer-extra` | a performer the linked scene doesn't list |
| `performer-missing` | a performer the linked scene lists and your library doesn't. Without men, as many libraries leave them out on purpose: [`performers`](#performers) changes that |
| `name-says` | the file name holds the name of a performer you have, and the video doesn't list them. Names made only of words your file names are full of are left out |
| `same-person` | two performers with one stash-box link, or one's name is the other's alias |
| `bare` | no title, performers, studio or link |

Performers are compared by stash-box id first, then by name and aliases. An alias in
common doesn't count when the stash-box has the two as different people. `name-says`
looks only at names of two words or more, and only at videos without a stash-box
answer. Copies that wait in quarantine are left out.

The report prints 20 findings per check; `--limit 0` prints all. Its last lines say
how much was checked. A video that couldn't be checked is counted there, never
passed as fine.

**The stash-box's side.** `--lookup` asks about every linked video once and keeps
the answers in the ledger, several videos a second at best, so a large library takes
hours. Stop it with Ctrl-C whenever you like, or give it a time, as in
`--for 2h`. The next `--lookup` goes on from there, and later ones ask only about
new links. `--refresh` asks about all of them again. It asks the stash-box in
`sources.stash_box_endpoint`, or all the server has when that is not set.

**Damaged files.** `--files` needs the library's disk: `sidecars.access` set to
`local` or `ssh`, and `sidecars.path_map` ([access](#access)).

| | `--files` | `--files=full` |
|---|---|---|
| How | compares the sizes in each file's header with the file | plays every file to the end with ffmpeg |
| Finds | cut downloads, a missing index, empty files | the same, and damage in the middle |
| Reads | a few KB per file | everything |
| Kinds | MP4, M4V, MOV, MKV, WebM, AVI, WMV | whatever ffmpeg plays |
| Takes | minutes to an hour | days for a large library |

Both keep their results and check a file again only when its size or date has
changed, or when it was damaged the last time. `--for` works here too. The full one
needs ffmpeg on the computer that runs custodian, and with `access: ssh` every file
crosses the network. Bytes after the end of a complete video, which some shops add,
are not damage. A file whose bytes decay on the disk while its size and date stay
the same is not noticed by later runs: that is what the file system's own checks are
for, such as a ZFS scrub.

**A finding that is no mistake** can be settled, by the id and the check it was
printed with:

```sh
custodian audit ok 1234 length           # this is right, leave it out from now on
custodian audit ok --list
custodian audit ok 1234 length --remove
```

It comes back when either side changes what it says.

#### `audit fix`

Makes the library agree with the other side of a finding: the stash-box entry, or
the file name. **Dry run by default.**

```sh
custodian audit fix --check name-says                # show what it would do for all of them
custodian audit fix --check name-says --commit       # do it, after a typed YES
custodian audit fix 1234 1240 --check length         # only these videos
custodian undo --run 57                              # take a run back
```

| Check | What it does |
|---|---|
| `performer-extra` | takes the performer off the video |
| `performer-missing`, `name-says` | adds the performer |
| `studio` | sets the entry's studio |
| `link`, `length` | takes the stash-box link off. Titles and other details that came with it stay |
| `damaged`, `same-person`, `bare` | nothing: get another copy, merge the two on the server, or try `custodian identify` |

Without ids it takes every finding of the check, so settle those that are no mistake
first (`audit ok`), or name the videos. These are done only for videos named by
their id, because they are often wrong:

- taking a link off
- a performer whose alias is in the file name, not their name
- anything from an entry when the video's length says the link may be wrong

It makes no performers or studios. One your library doesn't have is left out, and the
report names it: add it on the server, sync, and run it again. The same goes for a
name that two of your performers share.

It goes by the last sync. A video whose performers, studio or links have changed
since is left alone. With `--commit` it shows the changes first and then makes exactly
those. `custodian undo --run` puts them back, except where somebody has changed the
video since.

| Flag | Default | Meaning |
|---|---|---|
| `--check` | | whose findings to correct, comma-separated (required) |
| `--performer` | | only videos listing this performer |
| `--genders`, `--not-genders` | [`performers`](#performers) | whose missing performers to add |
| `--commit` | off | make the changes |
| `--yes` | off | skip the typed `YES` |

### `custodian log`

Prints the mutation log, newest first: every write Custodian made, recorded
before it was sent and stamped with its outcome afterwards, so a run that died
mid-way still shows what it was attempting. A dry run writes nothing here.

| Flag | Default | Meaning |
|---|---|---|
| `--limit N` | 50 | how many entries to print (0 = all) |

### `custodian status`

The headline numbers: the library, the groups by verdict, and what can be
reclaimed.

`--json` emits the same figures as a JSON object.

### `custodian config`

| Subcommand | What it does |
|---|---|
| `init` | write a default config file, refusing to overwrite an existing one |
| `path` | print the config file path in use |
| `show` | print the *effective* config: defaults merged with your overrides |
| `validate` | check the file for retired keys and bad values |

`validate` exists because YAML has no notion of a key that used to mean
something. yaml.v3 silently drops a key with no matching field, so a config
written for an older Custodian keeps loading and quietly stops meaning
anything. `validate` names each retired key and what replaced it:

```
~/.config/custodian/config.yaml

  apply     retired — `apply` has one behaviour: union, tag, quarantine. It
            is a dry run unless you pass --commit. The loser and keeper tags
            are quarantine.tag and quarantine.mistag_tag
  merge     retired — the union policy comes from stash-go
            (DefaultUnionPolicy) so every project here merges scenes the same
            way
  scoring   retired — the keeper rules are built in and ordered resolution
            tier -> bitrate -> codec -> size -> filed location -> older scene
            id; `custodian plan` quotes which one decided each group…
```

### `custodian doctor`

Read-only. Checks that Stash answers, that the ledger is readable, that the
sidecar backend opens — with `access: stash` this asks the custodian-fs
plugin for its version first, and says plainly whether it is missing,
disabled or too old rather than just "cannot be opened" (see
[Stash-plugin access](#stash-plugin-access-access-stash)) — and that
`sidecars.path_map` resolves real library paths to videos this machine can
actually see (skipped for `access: stash`, which ignores `path_map`). On
Cove it also checks that `quarantine.dir` exists inside one of Cove's
library folders, which `apply` needs, and says that the backup is Cove's own,
on the Cove server — then
prints a **gap report** from the ledger
(REBUILD.md §7 phase 0): files with no phash, files sitting in the
quarantine directory that no quarantined group holds ("foreign" quarantine:
put there by hand, left by a failed delete, or a copy Stash re-created there),
scenes with no primary file, scenes tombstoned in the ledger but still
referenced by a live duplicate group, and how the ledger's last sync
compares to what Stash reports right now. Each finding is one line with a
suggested action. Run it after editing the config, and before the first
`--commit`.

```
gap report:
  phash gap:      1401 files, 2.34 TiB, 1 with a stash_id already — `custodian doctor --generate-phashes`
                    /data/tmp4: 1360 of 4071 live
                    /data/tmp3: 23 of 5040 live
                    /data/_quarantine: 16 of 16 live
  quarantine:     16 foreign file(s), 13.86 GiB — no quarantined group holds them; `custodian adopt` takes over an earlier ledger's, else inspect by hand
                    /data/_quarantine/…
  no primary:     none
  tombstoned:     none
  sync age:       last 2026-08-28T08:50:29Z (incremental); ledger matches Stash at 61217 scenes
```

`--generate-phashes` switches `doctor` into a different mode: it collects
the scene ids of every live file with no phash and, with `--commit`, hands
them to Stash's generate task (`MetadataGenerate`, `Phashes: true`), waits
for the job, then re-fetches those scenes by id and upserts them into the
ledger — `MetadataGenerate` does not bump `scene.updated_at`, so an
incremental `sync` would never notice they changed. **Dry run by default.**

```
generate phashes: 1401 file(s) with none
  first paths:
    /data/Some Performer/2009-12-21_Some.Performer-Some.Scene.Title_480p.mp4
    /data/_quarantine/…

DRY RUN — nothing was sent to Stash. Re-run with --commit to act.
```

| Flag | Default | Meaning |
|---|---|---|
| `--sample N` | 5 | how many real library paths to test the mapping against |
| `--path PATH` | — | test one Stash path instead of sampling |
| `--json` | off | emit the gap report as JSON instead of the text checks |
| `--generate-phashes` | off | generate phashes for every live file that has none, instead of printing the report |
| `--commit` | off | with `--generate-phashes`, actually start the job |
| `--yes` | off | skip the interactive YES prompt (still needs `--commit`) |
| `--limit N` | 0 | with `--generate-phashes`, cap how many files are acted on |

### `custodian mcp`

Lets an AI app such as Claude Desktop work with your library: "where does it
stand?", "why are these two a group?", "what would apply do?", and, if you allow
it, "do it". It is a [Model Context Protocol](https://modelcontextprotocol.io)
server over stdio. Agents with a shell can use the skill in [llm/](llm/README.md).

**Quick start.** For Claude Desktop, put this in `claude_desktop_config.json`
(Settings → Developer → Edit Config) and restart the app:

```json
{
  "mcpServers": {
    "custodian": {
      "command": "/full/path/to/custodian",
      "args": ["mcp"],
      "env": { "STASH_API_KEY": "your key" }
    }
  }
}
```

For Claude Code: `claude mcp add custodian -- custodian mcp`.

Then ask: "What does custodian say about my library, and what should I do next?"

Apps started from a menu do not see variables set in your shell, so the API key
goes in `env`, under the name `stash.api_key_env` gives (on Cove, those under
`cove`). The app may also start in another folder: if your config or ledger lies
beside your work instead of in its usual place, pass `--config` and `--ledger` with
full paths.

**Allowing more.** As installed, the AI can read and preview, and changes neither
the ledger nor the library. For everything else it names the command for you to
run. What it may change is a list in Custodian's config, by group:

```yaml
mcp:
  allow: [ledger, apply]      # any of ledger, apply, organize, identify
```

Restart the app afterwards. The groups are off until you list them, also after an
update.

| Tool | Group | What it does |
|---|---|---|
| `library_status` | | scenes, files, groups by verdict, space to free, age of the last sync and scan |
| `list_duplicates` | | groups with their files, the most space to free first |
| `explain_group` | | one group: files, evidence, known runtimes, why the keeper was chosen |
| `pending_effects` | | in numbers, what `apply` would quarantine, tag and drop, from the ledger alone |
| `check_setup` | | whether the server, the ledger and the library's files can be reached |
| `next_step` | | what to run next, and why |
| `show_log` | | every write Custodian made, as `custodian log` |
| `audit_library` | | what looks wrong: details that differ from the stash-box, names, damaged files. Goes by what `audit --lookup` and `audit --files` have gathered |
| `plan_preview` | | which copy `plan` would keep, and why, without storing it |
| `apply_preview` | | every file `apply` would move, every field and tag it would change, and what it would leave alone |
| `undo_preview` | | the same for `undo`, of one group or one apply run |
| `file_preview` | | what `file` would move and rename |
| `captions_preview` | | which loose subtitles match which scenes, and where they would go |
| `identify_preview` | | what scenes would be identified as, by their URL or through a stash-box |
| `fix_preview` | | what correcting findings of `audit_library` would change |
| `refresh_preview` | | what `refresh` would change, asking about 500 entries at most |
| `job_status` | | how a slow job is going, and its result |
| `stop_job` | | stops one; what was done stays done and is reported |
| `sync_library` | `ledger` | `sync`, also `--full` |
| `scan_library` | `ledger` | `scan` with its usual tolerances |
| `fetch_runtimes` | `ledger` | `canon` |
| `rejudge_groups` | `ledger` | `rejudge` with its usual tolerances |
| `plan_groups` | `ledger` | `plan`, for all groups or only the named ones: stores the keepers, moves nothing |
| `rule_on_group` | `ledger` | records your ruling: confirm, dismiss or restore |
| `mark_complete` | `ledger` | records that you checked a file and it is whole, or takes that back |
| `apply_groups` | `apply` | does what `apply_preview` showed |
| `undo_groups` | `apply` | does what `undo_preview` showed |
| `file_apply` | `organize` | does what `file_preview` showed |
| `captions_apply` | `organize` | does what `captions_preview` showed |
| `identify_apply` | `identify` | does what `identify_preview` showed |
| `fix_apply` | `identify` | does what `fix_preview` showed; `custodian undo --run` takes it back |
| `refresh_apply` | `identify` | does what `refresh_preview` showed, and makes what that needs; `custodian undo --run` takes it back |

**Preview, then apply.** The tools of `apply`, `organize` and `identify` take
nothing but the id of a preview, and optionally a choice among its entries. They do
exactly what it showed. A group, file or scene that has changed since, in the
ledger, on the server or on disk, is left as it is and reported. A preview works
once, for an hour, until a newer one replaces it. All checks of the command line
stay, such as the verified database backup before `apply`, and none can be switched
off by the AI. The tools tell the AI to show you the preview and wait for your yes;
whether it does is up to the AI, so keep your app's question before each call on
for these tools.

**Taking it back.** Ask for it to be undone, or run `custodian undo --run N`; the
answer of `apply_groups` and `custodian log` give the run. Undo works until `prune`.
It leaves fields that were edited since as they are, and it does not take the
wrong-metadata tag (`quarantine.mistag_tag`) off. There is no undo for `file`,
`captions` and `identify`, here or on the command line: the log has every old path
and what was written.

**Slow work** runs on in the background, one job at a time, and the AI can follow or
stop it. When you close the app, or the program is told to end, the job finishes the
file or group it is on and ends. If the program is killed, `custodian log` shows what it was on as `PENDING`,
and undo still knows all that was done.

**Loose subtitles.** The AI cannot name a folder. `captions_preview` is there once
you have listed the folders it may match, under names of your choice:

```yaml
mcp:
  caption_dirs:
    downloads: /home/me/Downloads/subs
```

**What it will never do:** delete. `prune` is in no group and no tool runs it. Nor
can it change the config, choose another server, ledger, folder or quarantine, point
the ledger at another server (`sync --rebind-server`), or start a phash job.

**What the AI sees leaves your computer** when the AI runs in the cloud: file
names, folders and titles go to the company behind it. With `--hide-names` it
gets numbers and made-up group ids instead, without names, folders, titles, file
hashes or the notes that may quote them. Scene ids stay the media server's own.
It can then no longer give you a command for one group; it names the
`custodian groups review` page that shows the group. Group ids last until the
server restarts. Previews of changes, what applies them, and rulings are left out
then, whatever the config allows: without names you could not tell what you agree to.

`identify_preview` asks the media server's scrapers, so the scenes' URLs or
fingerprints go to those sites, as they do when you identify in the server itself.
`--disable identify_preview` leaves it out.

| Flag | Default | Meaning |
|---|---|---|
| `--ledger PATH` | | as for every command |
| `--hide-names` | off | keep names, folders, titles and hashes from the AI |
| `--disable NAMES` | | comma-separated tools to leave out; without its preview, the tool that applies it goes too |

Reading and previews take no run lock, so it can stay open while you work in a
terminal, and it sees the result at the next question. Tools that write take it as
the commands do, and say so when another command holds it.

It never upgrades a ledger from an older version: run `custodian status` once
after updating Custodian. An SSH host it has not met yet is refused here, whatever
`accept_new_host_key` says: connect to it once with `ssh`, or with that setting on
run `custodian doctor` in a terminal.

## Configuration reference

`custodian config init` writes a fully commented file; every field is
documented inline in
[`internal/config/default.yaml`](internal/config/default.yaml). The shape:

```yaml
stash:
  url: http://localhost:9999
  api_key_env: STASH_API_KEY     # name of the env var, never the key itself

cove:
  url: ""                        # set it to use Cove instead of Stash
  username: ""                   # log in (fast); the password comes from
  password_env: COVE_PASSWORD    #   this env var
  api_token_env: COVE_API_TOKEN  # slow fallback when no username is set
  timeout: 10m                   # one call; Cove backs up and merges in one

scan:
  phash_distance: 4              # used by the phash generator only
  duration_diff_seconds: 1.0

organize:
  base_dir: /data
  path_template: "{performer}/{date}_{performers}-{title}_{resolution}.{ext}"
  space_char: "."
  folder_space_char: " "
  performer_strategy: first_alphabetical
  max_performers_in_filename: 3
  required_fields: [performer, date]
  rename_in_place: true
  unicode_names: false           # true keeps Zoë, 花子; re-spells filed paths

sidecars:
  enabled: true
  extensions: [srt, ass, ssa, vtt, sub, idx, smi]
  access: auto                   # auto | local | ssh | stash | cove | off
  path_map: []
  ssh: {host: "", port: 22, user: "", key_file: "", known_hosts_file: ""}

quarantine:
  dir: /data/_quarantine
  tag: _custodian_quarantine
  mistag_tag: _custodian_mistag
  backup_dir: ""                 # empty → ~/.local/share/custodian/backups

sources:
  stash_box_endpoint: ""
  fss:
    db: ""
    json_dir: ""

mcp:                             # what an AI app may do (custodian mcp)
  allow: []                      # any of ledger, apply, organize, identify
  caption_dirs: {}               # name: folder with loose subtitles

performers:                      # whom refresh and audit are about
  genders: []                    # only these
  not_genders: [male]            # everybody but these

ledger: ""                       # empty → ~/.local/share/custodian/custodian.ledger.sqlite
verbose: 0                       # 1 and 2 are -v and -vv

commands:                        # any option of any command
  refresh:
    what: [title, date, tags]
  prune:
    age: 60d
```

### `stash`

The API key is read from the environment variable named in `api_key_env` and
never written to the config file, never logged, and never stored on the loaded
config struct. Leave the variable unset if your Stash has no key.

### `cove`

Setting `cove.url` points custodian at a [Cove](https://yourcove.net) server
instead of Stash; the `stash` section is then not used. Give `username` and
put the password in the environment variable `password_env` names: Cove
answers a logged-in session about a millisecond per request, an API token
(`api_token_env`, used only when no username is set) about 220. A ledger
belongs to the server it first synced from and refuses any other.

Every command runs on Cove. Where Cove works differently from Stash:

- `sync` — always a full sync, which also tombstones what is gone: Cove does
  not count a file move as an update, so an incremental one could miss it.
  Cove only hands out fingerprints one video at a time, so a sync reads every
  video (eight at once); log in rather than use a token, or it is slow. Cove
  allows about ten logins a minute: custodian logs in once per command and
  waits out a refusal (up to about a minute).
- `scan` — every generator. `phash` runs Cove's own duplicate search, which
  never groups past a phash distance of 16, so a larger
  `scan.phash_distance` is refused.
- `plan`, `rejudge`, `status`, `groups` (with `review`, `dismiss` and `confirm`),
  `log`, `doctor` — as on Stash.
- `apply`, `prune` and `undo`, multifile groups included, with the
  differences below.
- `canon` — the stash-box is one of Cove's metadata servers (Settings →
  Metadata servers in Cove, with its API key; custodian never sees the key).
  `--endpoint`, or `sources.stash_box_endpoint`, names it by its endpoint
  URL; with neither, Cove's only metadata server is used. Each scene's entry
  is fetched through Cove by the remote id the video carries for that
  endpoint (Cove's analogue of a stash_id), and its duration is the
  canonical runtime. A Cove with no such metadata server, or one Cove cannot
  reach, is an error and every stored runtime stays; an entry the server no
  longer has is an answer, and that scene's runtime is removed, as on Stash.
  FSS works as on Stash.
- `identify` — `--via stash-box` pre-screens with a fingerprint search
  through Cove's metadata server and hands the selected videos to Cove's own
  identify job. Cove scores each candidate and applies one only at or above
  the confidence its identify settings ask for (95% by default), so a
  selected video may stay unidentified; the report quotes Cove's own count
  ("Researched 2 videos: 1 applied, 1 below 95% confidence, …"). It fills
  empty fields and leaves the ones already set. `--via url` asks Cove's video
  scrapers (Stash-format YAML scrapers in Cove's scraper folder work) about
  each URL; the empty fields are filled as on Stash. It needs no metadata
  server, unless a scrape names a stash-box entry, which is then handed to
  Cove's identify job.
- `file` — Cove cannot rename a file or create a folder, so Custodian does
  both on the library's disk, if it can reach it:

  ```yaml
  sidecars:
    access: ssh                  # or local, with the library mounted here
    path_map:
      - {stash: /media, local: /srv/media}     # Cove's path: the disk's
    ssh: {host: nas.example, user: me}
  ```

  After each rename Cove scans that one file, recognises it and keeps its
  video with everything on it. One Cove does not recognise is put back under
  its old name and reported. Files under 64 KiB are left alone, since Cove
  would take them for new videos. Files are never copied to another disk, and
  never replace one. If Cove is busy with a long job for two minutes, the run
  stops; run it again later. Subtitles follow their video; one that Cove had
  as a text item is also listed under its old name until Cove's next clean.

  Without access to the disk (`access: auto` or `cove`) Cove moves the files,
  each only when its target keeps the file's name and its folder is there.
  Every other one is listed as `[NOT POSSIBLE]` with the reason ("it would
  have to be renamed …", "… does not exist on the Cove server …") and counted,
  and stays where it is. The `{stem}` template variable (the file's current
  name) with `space_char: " "` keeps names, e.g.
  `path_template: "{studio}/{stem}.{ext}"`; create the folders in the library
  and scan them in Cove first. Subtitles follow through Cove as for `apply`.
- `captions` — `scan` works: performer and studio names come from Cove, and
  subtitles are read through Cove (`--dir` a Cove path; they must have been
  found by a Cove library scan) or from a folder on this machine. `apply`
  places a subtitle only when it already carries its video's name
  (`<video-stem>.<lang>.srt`) and Cove knows it: Cove cannot rename a file
  or take one in from this machine, so every other placement is left alone,
  reported as "not possible on Cove".
- `doctor --generate-phashes` — Cove's generate job computes the phashes of
  the videos that have none; custodian waits for it and reads them back, as
  on Stash.

#### `apply`, `prune` and `undo` on Cove

- **Backup.** Cove has no backup download. Before its first write, every
  `--commit` run has Cove dump its database on the Cove server (its backup
  folder, `/backups` in the container) and goes on only if Cove reports a
  file of a believable size (at least 4 KiB; a pg_dump of even an empty
  library is larger). Cove dumps inside the request, which on a big library
  takes minutes: `cove.timeout` defaults to 10m. The report and the
  mutation log say where it is (`backup: /backups/cove_backup_….sql on the server`); restoring it is
  done on the Cove host. The changes JSON goes into `quarantine.backup_dir`
  on this machine, named after the server's backup.
- **Folders.** Cove moves a file only into a folder that already exists, has
  no way to create one, and would move a file outside its library without a
  word. So `quarantine.dir` must exist inside one of Cove's library folders —
  `apply` refuses to start otherwise, and `doctor` checks it. `undo` puts a
  file back only into its original folder: if that folder is gone, the loser
  stays in quarantine, still tagged, with the reason; create the folder and
  undo again.
- **No renames.** Cove keeps a file's name when it moves it. A loser keeps
  its own name in quarantine, so a group is **skipped**, before anything is
  written, when a loser's name (compared without its extension and without
  case, as subtitles are matched) is already taken in the quarantine folder —
  by a video, or by a subtitle left there — or is shared with another loser
  of the same group. The reason names the file; the group waits until the
  name is free (prune or undo what holds it), or until one file is renamed
  in the library and synced. On Stash such a loser is renamed `<name>_<id>`
  instead. `undo` brings a file back under the name it has: to the earliest
  place it came from under that name; one that sits outside quarantine
  under another name (moved out and renamed by hand) is left where it is.
- **Keeper on disk.** Cove keeps listing a file deleted or moved behind its
  back until its library is cleaned (and, in tests, re-imported small files
  moved by hand as new videos, leaving the old one pointing at nothing).
  Before it merges or deletes anything, `prune` looks for the keeper's file
  on Cove's disk through Cove's own file browser; a keeper that is not there
  holds its group, losers untouched, with the reason. Clean or scan the
  library in Cove, then `custodian sync`.
- **Merge.** Cove's own merge would add the losers' tags to the keeper
  (custodian's quarantine tag among them), fill its empty fields from the
  losers and union its links. `prune` pins the keeper's title, code,
  details, director, date, studio, organized flag, tags, performers, URLs
  and remote ids in the merge itself, then checks them and puts back any
  that moved, as Stash's merge leaves them; the losers' files and play
  history go to the keeper. Ratings are Cove's per user and custodian does
  not touch them: a loser's rating carries onto a keeper nobody rated.
- **Sidecars.** With `sidecars.access: auto` (the default) on Cove,
  subtitles move through Cove itself (`access: cove`): a subtitle a library
  scan found is a Cove *text* with a file id, which Cove moves; the video is
  rescanned afterwards so Cove attaches the caption at its new place. No
  mount, SSH account or path map is involved (`path_map` must be empty). A
  subtitle Cove knows only as a caption — no library scan has seen it — is
  named in the report and left where it is: scan its folder in Cove first.
  When Cove answers that it moved nothing, the subtitle counts as already at
  its destination only if a file of that name is seen there; otherwise (Cove
  says the same of a file missing on disk) it is a failure, and the subtitle
  is never deleted on the strength of it.
  A subtitle that could only follow the keeper renamed (`prune` hands a
  deleted loser's subtitles to the keeper under the keeper's name) stays in
  quarantine, reported as such; one the keeper already has is deleted with
  its video, through Cove, as on Stash. Custodian never touches the disk
  itself on Cove.
- Cove serves a read from a one-second cache; custodian waits that out
  before reading a video it has just written.

### `scan`

`phash_distance` and `duration_diff_seconds` are passed to Stash's
`findDuplicateScenes` and affect the `phash` generator only. Distance 0 is
byte-equivalent perceptual hashes; 4 catches re-encodes; above 8 the false
positives outnumber the finds. Loosening it is not the way to find more
duplicates — the `stash_id` signal finds two orders of magnitude more. Each group
says how far apart its copies really are (`3 bits apart`); that can be more than the
distance set, since Stash also groups two copies that are only both close to a third.

The duration tolerances that decide `certain` versus `conflicted` are `scan`
flags, not config: they are a judgement call you make per run.

### `organize`

Template variables, filled from the scene's metadata:

| Variable | Value |
|---|---|
| `{performer}` | primary performer, per `performer_strategy` |
| `{performers}` | all performers joined by `_`, omitted entirely above `max_performers_in_filename` |
| `{studio}` | studio name |
| `{studio_path}` | the studio under its parents, a folder each: `Network/Studio`, or just `Studio` without a parent. For folders only, not the file name |
| `{title}` | scene title |
| `{date}` | scene date, `YYYY-MM-DD` |
| `{year}` | the first four characters of the date |
| `{resolution}` | `480p`, `720p`, `1080p`, `4k`, `8k` |
| `{ext}` | file extension |
| `{stem}` | the file's current name without its extension |
| `{id}` | the server's scene id — always unique, the fallback |

Folder separators in the template create subdirectories. `space_char` applies
to filename components, `folder_space_char` to folder names, so
`Some Performer` can stay a readable folder while becoming
`Some.Performer` in the filename. A path over 240 bytes has its filename
truncated with an `_{id}` suffix, and any folder name over 255 bytes is cut
to fit, on a character boundary.

Names keep printable ASCII only by default: `Zoë Bloom` files as `Zo Bloom`,
and a required folder field with no ASCII left (`田中さくら`) is refused, not
filed under `base_dir`. `unicode_names: true` keeps letters, digits and combining
marks in any script, normalised so one name always spells one way. Turning it
on changes the target of every filed scene whose metadata has such a letter,
so the next `custodian file` moves them: read its dry run first.

Two studio-first alternatives, for a Whisparr-compatible layout:

```yaml
path_template: "{studio}/{date} - {title}/{date}_{performer}-{title}_{resolution}.{ext}"
path_template: "{studio}/{date}_{performer}-{title}_{resolution}.{ext}"
```

With parent studios as folders, the parents are read from the server on every
run, so a studio given a parent there moves with the next `custodian file`:

```yaml
path_template: "{studio_path}/{year}/{date} - {performers} - {title}.{ext}"
```

A scene with no studio is left where it is under these (`{studio} is
missing`), not filed straight into `base_dir`; so is a scene whose
`{performers}` folder is empty because it has more performers than
`max_performers_in_filename`. `..` is refused in `path_template`.

`base_dir` is also what the keeper's location tiebreak reads: a file already
under it counts as filed.

### `quarantine`

`dir` is in **the server's** path notation and must sit inside a configured
Stash library path, or `moveFiles` refuses. It need not exist — `moveFiles`
creates it.

`backup_dir` is on the machine running Custodian, and empty means
`~/.local/share/custodian/backups`.

### `sources`

Both are optional and only feed `custodian canon`. Set
`stash_box_endpoint` when your Stash has more than one stash-box configured
and you do not want to pass `--endpoint` every time. `fss.db` and
`fss.json_dir` may both be set; the two are read together.

### `mcp`

Read by `custodian mcp` only. `allow` lists what an AI app may do beyond reading and
previewing, and an unknown name in it stops the server from starting. `caption_dirs`
gives folders with loose subtitles a name the AI can use; each needs its full path,
or one in the media server's own notation. See [`custodian mcp`](#custodian-mcp).

### `performers`

Which performers `refresh` and `audit` are about, by gender: `male`, `female`,
`transgender_male`, `transgender_female`, `intersex`, `non_binary` and `unknown`. `genders`
names those you want, `not_genders` those you don't; `genders` wins when it names any.
Without either in your config, men are left out. `not_genders: []` takes everybody.

### `commands`

Every option of every command can be set here instead of typed each time: the command's
name, then the option with `_` for `-`. Subcommands are written as you type them, such as
`audit fix:`. An option on the command line wins. `custodian config init` writes a file
that lists them all with their defaults.

```yaml
commands:
  refresh:
    what: [title, date, tags]
    max_changes: 500
  audit fix:
    check: performer-missing
```

Two kinds are left out on purpose, and `custodian config validate` says so if you try.
`--commit` and `--yes`, so that no line in a file ever changes your library. And
what is about one run alone: `--run`, `--keep`, `--only`, `--undo`, `--reason`, `--list`,
`--remove`, `--rebind-server` and `--forget-pending`.

### Retired keys

`scoring`, `review_policy`, `apply`, `merge`, `orphans` and
`stash_box_fingerprints` no longer exist. `custodian config validate` names
each one it finds and what took its place, and every command still loads a
config file that has one — that grace is only for these six names.

### Unknown keys

Any other key with no matching field is refused at load time: `sidecars:
path_maps:` (the mapping typo'd) stops with `unknown key "path_maps" (did
you mean "path_map"?)` rather than quietly leaving `sidecars.path_map` at
its default and the library unreachable with nothing to say why. The
suggestion is by edit distance against the keys valid at that point in the
file, so a typo two or three characters off still gets named correctly.

## Safety model

1. **Dry run is the default.** Every command that writes anything computes its
   plan in full and writes nothing without `--commit`. That protection is
   never removed.
2. **`--commit` asks for a typed `YES`**, with a summary of what will happen.
   `--yes` bypasses the prompt for scripted use, but `--commit` is still
   required separately, so no single typo can start a destructive run.
3. **A verified database backup precedes every commit.** `apply` and `prune`
   download Stash's database, verify it is real SQLite rather than a zip of
   blobs, and refuse to continue if they cannot. A manifest is written beside
   it.
4. **Quarantine, not deletion.** `apply` moves a loser's file into a directory
   inside the library and tags its scene. The scene stays in Stash, visible
   and rescuable, until `prune` — a separate, deliberate command — removes it
   30 days later.
5. **Every write is logged before it is sent.** The mutation log records what,
   when, from and to, including sidecar and quarantine moves, and is stamped
   with the outcome afterwards. `custodian log` reads it; `prune` and `undo`
   depend on it.
6. **A changes file per commit run.** `<backup-name>.changes.json` records the
   keeper's pre-union field values, each loser's original path, the sidecars
   moved, and the tag added.
7. **`undo` reverses an apply** from that log, and only ever removes what
   Custodian added. It refuses to move a file back onto a path something else
   now occupies, or into the quarantine directory, and skips restoring any
   keeper field someone has changed since. A group is on record from its first
   write, so one that failed or was interrupted part-way can still be undone.
8. **`prune` is the only irreversible step**, it runs only on what was
   quarantined and logged, it skips anything that was un-tagged, and its
   verified backup is its reversal.
9. **The API key is never logged and never stored in the config file** — only
   the name of the environment variable is.
10. **Sidecars are never overwritten.** A subtitle whose destination exists is
    left in place and reported. Cross-filesystem moves copy to a temporary
    name first, so an interrupted copy cannot leave a truncated subtitle where
    Stash would index it.

## Reviewing in Stash

`custodian groups review` shows the groups side by side in a browser. Beyond
that, review happens in Stash's own interface, through tags, because that is
where the video player, the metadata and the muscle memory already are.

| Tag | On | Means |
|---|---|---|
| `_custodian_quarantine` | every loser `apply` quarantined | its file has moved to the quarantine directory and `prune` will delete it after 30 days |
| `_custodian_mistag` | every scene in a `mistag` group | neither copy matches the canonical runtime, or one is longer than it. The metadata is wrong, not the file |

Both tag names are configurable under `quarantine`.

The two tags say where a scene stands with Custodian, not what it is, so the
union never carries them: a loser that is already tagged — its group is being
retried after a failed move, or it was quarantined under an earlier group —
hands the keeper every tag but these. A keeper found carrying
`_custodian_quarantine` has it removed before the union, and the report says
so: a keeper is by definition not something to review and delete. (Found by
name, or by id when the tag was renamed in Stash and kept its old name as an
alias.)

**To review a quarantine:** filter Stash by `_custodian_quarantine`, play what
you are unsure of, and remove the tag from anything that should stay. `prune`
skips any group with an un-tagged loser, so an un-tag is a veto — no further
action needed. Then run `custodian undo <signature>` to put the file back
where it was.

**To review mis-tags:** filter by `_custodian_mistag`. These are scenes whose
`stash_id` points at the wrong stash-box entry. Custodian will not touch them:
the fix is to correct the `stash_id` in Stash, then re-run `sync`, `scan`,
`canon` and `rejudge`. The runtime stored for the old `stash_id` is dropped
as soon as `sync` sees the new one; `canon` fetches the right entry's.

**To dismiss a group permanently**, run
`custodian groups dismiss <signature>`. The decision is keyed on the set of
file hashes rather than scene ids, so it survives a merge or a rescan — scene
ids do not — and it follows every two of those files into any group they turn
up in later.

## Sidecar files (subtitles)

A sidecar is a file that shares a video's name:

```
clip_1080p.mp4
clip_1080p.en.srt
clip_1080p.es.srt
```

### Why this needs special handling

Stash does **not** index subtitles as files. At scan time it looks next to
each video for `<stem>.srt` or `<stem>.<lang>.srt` and attaches what it finds
as a *property of the scene*. A caption therefore has no file id, no row in
the file table, no identity of its own. You can see this on any Stash
instance — a caption the UI is actively displaying returns nothing from
`findFiles`:

| `findFiles` query | count |
|---|---|
| path includes `.mp4` | 51,494 |
| path includes `.srt` | **0** |

`moveFiles` takes `ids: [ID!]`. There is nothing to pass it for a subtitle.
This is an API limitation, not a design choice. So Custodian moves sidecars
itself — the only part of the tool that touches the filesystem directly, and
the reason `sidecars.path_map` exists.

When a video moves or is renamed, its sidecars follow, keeping their language
suffix:

```
tmp2/clip_1080p.mp4      →  Some Performer/2024-01-01_Clip_4k.mp4     (via Stash)
tmp2/clip_1080p.en.srt   →  Some Performer/2024-01-01_Clip_4k.en.srt  (via custodian)
tmp2/clip_1080p.es.srt   →  Some Performer/2024-01-01_Clip_4k.es.srt  (via custodian)
```

Preserving `.en` / `.es` is what keeps multi-language captions working: a bare
`<stem>.srt` is filed by Stash as language `00` (unknown), and two
unknown-language tracks would collide on the same filename.

### `access`

`sidecars.access` says how Custodian reaches the library's files, and every
command reads it the same way — the chain (`apply`, `prune`, `undo`, `file`),
`captions` and `doctor`:

| Value | Meaning |
|---|---|
| `auto` (or empty) | `cove` on Cove, else `ssh` when `sidecars.ssh.host` is set, otherwise `local` |
| `local` | this machine's filesystem — a mount, a mapped drive, or the NAS itself |
| `ssh` | SFTP to `sidecars.ssh.host`; a missing host or user is refused at startup |
| `stash` | through the custodian-fs Stash plugin, over the GraphQL connection Custodian already has — no mount, no SSH account. See [Stash-plugin access](#stash-plugin-access-access-stash) |
| `cove` | through Cove itself, which moves the subtitles it has scanned as texts; what `auto` means on Cove. See [`apply`, `prune` and `undo` on Cove](#apply-prune-and-undo-on-cove) |
| `off` (or `none`) | Custodian does not touch the library's files |

Case and surrounding spaces do not matter. Anything else — `lcoal`, `sftp` —
is an error naming the value, in every command. A typo is never read as
`local`: on a workstation that would look for the NAS's folders on the
workstation's own disk and report a library with no subtitles.

With `off`, videos move without their sidecars, and `captions` — whose whole
job is moving subtitle files — refuses to run rather than fall back to the
local disk.

`file` and `captions` open the backend only once they know there is something
to move, so a run with nothing to do needs no SSH connection. When there is
work, the connection is made before the confirmation prompt, and a NAS that
cannot be reached is one error up front. `apply`, `prune` and `undo` connect
at startup, before the backup and the prompt.

### `path_map`

This is the part people get wrong. Stash reports paths as seen from inside its
own process — usually `/data/...` in a Docker deployment, which often exists
nowhere else. Map that onto something the machine running Custodian can reach.
Longest matching prefix wins.

| Where Custodian runs | `path_map` |
|---|---|
| On the NAS itself | `stash: /data` → `local: /share/main/Videos` |
| Linux box, share mounted | `stash: /data` → `local: /mnt/nas/Videos` |
| Windows, mapped drive | `stash: /data` → `local: 'Z:\Videos'` |
| Windows, UNC path | `stash: /data` → `local: '\\nas\main\Videos'` |
| Same filesystem as Stash | leave `path_map` empty |

Windows paths are handled natively: backslashes, drive letters and UNC roots
are all understood, and prefix matching is case-insensitive for them.

### When the library isn't mounted

Use the SSH backend. It speaks SFTP rather than shelling out to `ssh`, which
matters for media filenames containing spaces, `+`, `(`, `'` and `&`.

```yaml
sidecars:
  access: ssh
  path_map:
    - stash: /data
      local: /share/main/Videos    # the path on the NAS
  ssh:
    host: nas.local
    user: me
    key_file: ~/.ssh/id_ed25519    # or leave empty to use ssh-agent
    password_env: SJ_SSH_PASSWORD  # secrets come from the environment
    accept_new_host_key: false
```

`local:` is the path **as the SFTP login sees it**, which is not always the
path on the NAS. Many NAS SFTP services root (chroot) each login at a share or
a home directory, so the same folder has a shorter name over SFTP:

```yaml
sidecars:
  access: ssh
  path_map:
    - stash: /data
      local: /Videos               # on the NAS: /share/main/Videos, but this
                                   # login is rooted at /share/main
```

`sftp me@nas.local` and `ls` shows what the login sees. A map written with the
NAS's own path against a rooted login points at nothing, and `custodian
doctor` fails every path with "video not visible".

Authentication order: explicit key, ssh-agent, then (without an explicit key)
`~/.ssh/id_ed25519` / `id_ecdsa` / `id_rsa`, then password. A key with a
passphrase works through ssh-agent, or with `passphrase_env`. Host keys are verified against
`~/.ssh/known_hosts`. `accept_new_host_key` trusts an *unknown* host on first
contact; a **changed** key on an already-known host is always rejected.

A server usually holds several host keys (ed25519, ecdsa, rsa) and
`known_hosts` usually holds one of them — whichever `ssh` was shown first.
Custodian asks the server for the key type already on record, as `ssh` does,
so a host you have connected to with `ssh` verifies against that same line.
(Before this, a NAS known by its ed25519 key was refused with
`knownhosts: key mismatch`, because a different, never-recorded key was the
one being compared.)

Connecting has a deadline at every step — dial, login and opening SFTP get
15 s each, so a host that accepts the connection and then
says nothing fails instead of hanging. Once open, the session is probed every
30 s with the same keepalive `ssh` uses; if a probe goes unanswered the
backend is marked down and the run stops before the next video
([When the library cannot be seen mid-run](#when-the-library-cannot-be-seen-mid-run))
rather than waiting many minutes on a dead socket. There is no reconnect:
re-run the command.

### Stash-plugin access (`access: stash`)

Use this when neither a mount nor an SSH account is available — only the
GraphQL connection Custodian already has to Stash. A small plugin,
**custodian-fs**, runs *on the Stash server* and performs the read, write,
rename and delete Custodian would otherwise do itself; Custodian reaches it
through Stash's `runPluginOperation`, the same call Stash uses for any
plugin.

```yaml
sidecars:
  access: stash
  path_map: []   # must be empty — see below
```

**Install it by hand.** Build `cmd/custodian-fs-plugin` for the machine
**Stash** runs on (not necessarily the one running Custodian), drop the
binary and `packaging/plugin/custodian-fs.yml` into Stash's plugins
directory, then **Settings → Plugins → Reload plugins**. The full steps,
including cross-compiling for an ARM NAS or a Windows Stash, are in
[`packaging/plugin/README.md`](packaging/plugin/README.md). If Stash runs in
a container, its library mount must be **read-write**: a read-only mount
makes every move the plugin attempts fail, which is the mount's doing and not
the plugin's.

Two things this mode does not tolerate, both caught by `custodian config
validate` and by `Load` (so a bad config is refused before any command runs,
not mid-move):

- **`sidecars.path_map` must be empty.** The plugin already sees Stash's own
  paths — `/data/...` from inside the container is exactly what it operates
  on — so a configured map would translate every path a second time, onto
  somewhere the plugin does not confine itself to and every operation would
  then be refused from.
- **`sidecars.extensions` must be the default list**
  (`srt, ass, ssa, vtt, sub, idx, smi`). The plugin is built to read and write
  exactly those seven types, for the confinement reasons in its own README; a
  narrower or wider list here would only be half-honoured, silently, so it is
  refused instead.

`custodian doctor` checks the plugin before anything else this mode needs:

```
sidecars:  srt, ass, ssa, vtt, sub, idx, smi
path_map:  ignored — the stash plugin already sees Stash's own paths
plugin:    custodian-fs 0.1.0 (protocol 1)
library:   stash plugin custodian-fs
paths:     testing 5
             ok   /data/Some Performer/clip.mp4
...
```

A plugin that never answers — not installed, disabled, or built for the
wrong architecture — is reported as **unavailable**; one that answers but
speaks a different protocol generation than this build of Custodian is
reported as **incompatible**. The two need different fixes (install/enable
it, versus upgrade whichever of the plugin or Custodian is older), so
`doctor` names them separately rather than folding both into one "cannot be
opened" failure, and stops there without running the sample-path check that
follows for `local` and `ssh` — it would only fail again for the same reason.
A plugin that answers but cannot read Stash's library roots (its callback to
Stash fails: TLS, a bound interface, no roots configured) is reported at the
same point, before any run starts.

Once the plugin answers, the same sample-path check `local` and `ssh` get
runs through it, and the same mid-run behaviour applies
([When the library cannot be seen mid-run](#when-the-library-cannot-be-seen-mid-run)):
a plugin that stops answering partway through a run is treated exactly like
a dropped SSH connection — the run stops before the next video rather than
leaving subtitles behind one at a time.

### Verify it before relying on it

```sh
custodian doctor
```

This takes real video paths from the ledger, resolves each through your
`path_map`, lists its folder and requires **the video itself** to be there. A
folder that merely reads back is not enough: a directory that does not exist
lists as empty, exactly like one with no subtitles in it, so the video — the
one file Stash has just said is there — is the proof that the map leads to the
library. A mapping that parses fine but points nowhere, a share that is not
mounted and an SFTP login rooted somewhere else all fail loudly here:

```
paths:     testing 5
             FAIL /data/Some Performer/clip.mp4
                  sidecar: video not visible through the library backend: /data/Some Performer/clip.mp4 should be at /mnt/nas/Videos/Some Performer/clip.mp4 on local filesystem
```

Use `--path /data/some/file.mp4` to probe one specific path. If only some
sampled paths fail, the ledger may be behind Stash — run `custodian sync` and
try again.

### When the library cannot be seen mid-run

`doctor` checks before a run; the same check runs during one. `file`, `apply`,
`prune` and `undo` look beside every video before Stash moves or deletes it,
and what they do about a failure depends on what it says:

| What the look reports | What happens to that video | What happens to the run |
|---|---|---|
| One folder cannot be read (permissions, a bad name) | moved or deleted anyway, with a note — a subtitle is never worth losing the reclaim over. `undo` moves the video too, but reports the group as failed and keeps it `quarantined`, so that running it again fetches the subtitles | carries on |
| Three different folders cannot be read with no successful look in between | the third video is left as it was | **stops** before the next video: a mount answering I/O errors to every folder is not there; one unreadable folder never stops a run, however many videos it holds |
| The **video is not visible** where `path_map` says it is | left exactly as it was: not tagged, not moved, not merged, not deleted | carries on; reported as a failure |
| Three videos **in a row** are not visible | — | **stops** before the next video: that is a library that is not there, not three stale paths |
| The **backend is gone** (the SSH connection dropped, the Stash plugin stopped answering or answers in a form it never uses) | left as it was | **stops** before the next video. With the Stash plugin, a read whose call fails in transit is tried once more first; a move, delete, write or folder creation is not, since it may have happened, and an empty, malformed or uncoded answer stops the run at once |

A stopped run exits with an error naming the reason. Everything it did before
stopping is in the mutation log and the changes JSON as usual, so `undo` and
`log` see it; nothing after the stop was touched. One invisible loser holds
its whole group. In `apply` every loser is looked at before the group's first
write, so the keeper does not take on the metadata of a scene that then stays
where it was, and no other loser of that group is tagged or moved. In `prune`
nothing is merged and nothing deleted, because the group's videos are deleted
in a single call. Dry runs apply the same rules, so the place to find out is
before `--commit`.

Fix the mount, the connection or `path_map`, confirm with `custodian doctor`,
and run the command again: it picks up where the stop left it. For `file`,
if files were moved outside custodian (or by an older build that kept their
old path), run `custodian sync --full` first.

After a run that moved subtitles, run a Stash scan over the affected folders
so the captions are re-attached.

## Known Stash behaviours

Verified against Stash v0.31.1 (schema 85). Each one cost a bug to discover;
none of them are guesses.

- `sceneMerge` does **not** union scene-level metadata. The caller passes
  `values`, which is why `apply` computes the union itself.
- Stash attaches a re-scanned file to an existing scene by **oshash/md5
  only**, never phash — so files that reach one scene *that way* are
  byte-equivalent. That is the `multifile` signal. `sceneMerge` and
  `sceneAssignFile` put files on a scene with no such check, which is why
  `scan` compares the fingerprints itself before believing it.
- Cross-scene identical-hash groups cannot persist: Stash folds them into one
  scene at scan time. Only the within-scene case exists.
- `findDuplicateScenes` is unpaginated. It has to be stream-decoded.
- `deleteFiles` removes the file from **disk**. `destroyFiles` removes only
  the database row, and the next scan re-adds the file. The names suggest the
  opposite of what they do.
- Subtitles have no file id, so `moveFiles` cannot move them. Filesystem
  access is the only route.
- `moveFiles` creates the destination directory itself. The quarantine
  directory need not pre-exist — it only has to lie inside a library path.
- `backup(download: true, includeBlobs: true)` returns a **zip** when blobs are
  stored on disk, which is the normal configuration. Only a raw-SQLite
  download can be verified, which is what the backup gate insists on.
- The `resolution` string on a file lies: 720-wide is not 720p, and 4K is
  reported as "Full HD". Use width and height.
- `SceneFilter.UpdatedAfter` works and is what makes incremental sync
  possible, but it is not mirrored into saved-filter criteria.

## Troubleshooting

**`custodian doctor` says the library cannot be opened.** The backend itself
failed to start — for `ssh`, the connection or the login. `sidecars.access` is
`auto`, which picks `ssh` when `sidecars.ssh.host` is set and `local`
otherwise; check it picked the one you meant.

**`doctor` fails every path with "video not visible".** The backend opened,
but the mapped path is not the library. The message names the path it looked
for and through which backend. On `local`: the share is not mounted, or
`path_map`'s `local:` is wrong. On `ssh`: `local:` must be the path as the
SFTP login sees it, and a login rooted at a share sees `/Videos`, not
`/share/main/Videos` — see [When the library isn't mounted](#when-the-library-isnt-mounted).

**A run stopped with "the library backend went away", "videos in a row are
not visible" or "could not be inspected for 3 videos in a row".** Custodian lost sight of the library partway through and
refused to move or delete videos whose subtitles it could no longer find —
see [When the library cannot be seen mid-run](#when-the-library-cannot-be-seen-mid-run).
Nothing after the stop was touched; fix access and re-run.

**`doctor` resolves paths but finds no sidecars.** That is a correct result if
there are none. `--path` a video you know has a subtitle beside it to be sure.

**`apply` refuses to start: no verified backup.** Stash returned a zip rather
than raw SQLite, which happens when blobs are stored on disk. That is the
gate working — a zip cannot be verified, and an unverified backup is not a
backup.

**`moveFiles` refuses the quarantine directory.** `quarantine.dir` must sit
inside a path Stash has configured as a library, in the server's own notation.
`/data/_quarantine` when the library is `/data`.

**`scan` reports far fewer groups than you expect.** Check
`without stash_id` in `custodian status`. The `stash_id` signal cannot see a
scene that has no stash-box entry, and on a typical library that is half of
it. `phash` and `filename` cover some of the rest.

**A group you disagree with keeps coming back.** `custodian groups dismiss
<signature>`. Decisions are keyed on the set of file oshashes, so a dismissal
survives a rescan, and a copy arriving later does not reopen it.

**Everything is `conflicted`.** The default duration tolerance is
`min(2%, 120s)`. Two copies of the same scene from different sources often
differ by more. `custodian canon` plus `custodian rejudge` is the principled
answer; `--tolerance-pct 10` is the blunt one.
