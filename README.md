# Custodian

[![CI](https://github.com/Anastylosis/Custodian/actions/workflows/ci.yml/badge.svg)](https://github.com/Anastylosis/Custodian/actions/workflows/ci.yml)
[![codecov](https://codecov.io/gh/Anastylosis/Custodian/branch/master/graph/badge.svg)](https://codecov.io/gh/Anastylosis/Custodian)
[![Release](https://img.shields.io/github/v/release/Anastylosis/Custodian)](https://github.com/Anastylosis/Custodian/releases/latest)
[![License](https://img.shields.io/github/license/Anastylosis/Custodian)](LICENSE)

Custodian finds duplicate videos in a [Stash](https://stashapp.cc)
or [Cove](https://yourcove.net) library and keeps one copy of each: the best
one you have. Before a duplicate goes, its tags, performers, links and other
metadata are merged into the copy that stays, so nothing you curated is lost.

It is built to be safe on a large library. Nothing is deleted when a
duplicate is found: it is moved aside and tagged, you can look at it in your
media server for as long as you like, and it is only removed when you run the
one command that removes things.

## Features

- **Finds duplicates several ways**: shared stash-box ids, perceptual hashes,
  identical files on one scene, file names, and title plus date.
- **Picks the best copy** by completeness first, then resolution, bitrate and
  codec, and explains every choice.
- **Never keeps a cut**: copies are measured against the scene's real runtime
  (from a stash-box or an [FSS](https://github.com/Anastylosis/FSS)
  catalogue), so a trimmed copy never beats the full one.
- **Quarantine before delete**: duplicates are moved into a quarantine folder
  and tagged; `undo` puts them back; `prune` removes them only after a
  database backup.
- **Subtitles follow their videos** when files are moved.
- **Reports what looks wrong**: details that differ from the stash-box, and
  damaged files. It only reports.
- **Organizes files** into folders and names from a template, if you want it
  to.
- **Works on Stash and Cove**, from one local ledger that keeps every step
  fast and every write on record.

## How it works

Custodian keeps a local ledger, a mirror of your server's scenes and files,
and works through a short chain of commands:

```
sync → scan → plan → apply → (wait) → prune
```

1. `sync` mirrors the library into the ledger.
2. `scan` finds groups of duplicates.
3. `plan` chooses the copy to keep in each group and says why.
4. `apply` merges the losers' metadata into the keeper, tags the losers and
   moves their files into the quarantine folder.
5. You check the quarantine in your media server. Anything you want back,
   `custodian undo` restores, or you remove the tag.
6. `prune`, weeks later, merges the losers into their keepers and deletes
   their files.

Every command that changes anything is a dry run unless you pass `--commit`,
and `--commit` asks you to type `YES` first.

## Supported servers

| Server | Versions | Notes |
|---|---|---|
| Stash | v0.32 or newer | Subtitles move through local or SSH access to the library, or the `custodian-fs` plugin |
| Cove | 1.9.0 | Every command works; organizing files needs access to the library's disk, since Cove cannot rename them (see the manual) |

## Install

**Homebrew** (macOS and Linux)

```sh
brew install anastylosis/tap/custodian
```

**Scoop** (Windows)

```powershell
scoop bucket add anastylosis https://github.com/Anastylosis/homebrew-tap
scoop install anastylosis/custodian
```

**Arch Linux** (AUR)

```sh
yay -S custodian
```

**Debian, Ubuntu, Fedora**: download the `.deb` or `.rpm` for your machine
from [Releases](https://github.com/Anastylosis/Custodian/releases), then

```sh
sudo dpkg -i custodian_*_amd64.deb      # Debian / Ubuntu
sudo rpm -i custodian-*.x86_64.rpm      # Fedora / RHEL
```

**Other systems**: download the archive for your platform from
[Releases](https://github.com/Anastylosis/Custodian/releases) (Linux and
macOS on amd64 and arm64, Windows on amd64) and extract the `custodian` binary.

**Docker**

```sh
docker run --rm -it \
  -v ~/.config/custodian-docker:/config \
  -v ~/.local/share/custodian-docker:/data \
  -e STASH_API_KEY \
  ghcr.io/anastylosis/custodian:latest doctor
```

The image keeps its config in `/config/custodian/config.yaml` and the ledger
and backups in `/data/custodian/`; mount both so they outlive the container.
Run `config init` the same way to write the first config. Custodian works
through Stash's or Cove's API, so the library itself need not be mounted. Mount
it only for `sidecars.access: local`, and map the server's paths to the
container's with `sidecars.path_map`.

**With Go** (1.26 or newer)

```sh
go install github.com/Anastylosis/Custodian/cmd/custodian@latest
```

The binary is self-contained: no cgo, no runtime dependencies.

## Quick start

Write a config file and point it at your server:

```sh
custodian config init
$EDITOR ~/.config/custodian/config.yaml
```

For Stash, set `stash.url` (and export `STASH_API_KEY` if your Stash uses
one). For Cove, set `cove.url` and `cove.username`, and export
`COVE_PASSWORD`.

Then:

```sh
custodian doctor            # check the server, the ledger and library access
custodian sync              # mirror the library
custodian scan              # find duplicates
custodian status            # see where the library stands
custodian plan | less       # read what would be kept, and why
custodian apply             # dry run: see exactly what would happen
custodian apply --commit    # quarantine the duplicates
# ...review the quarantine in your media server...
custodian prune --commit    # weeks later: delete them for good
```

## Commands

| Command | What it does |
|---|---|
| `sync` | mirror the server's scenes and files into the ledger |
| `scan` | find groups of duplicates |
| `canon` | fetch each scene's real runtime from a stash-box or an FSS catalogue |
| `rejudge` | re-check groups against those runtimes |
| `plan` | choose the copy to keep in every group |
| `apply` | merge metadata into the keeper and quarantine the rest |
| `undo` | reverse an apply, a refresh or an audit fix |
| `prune` | delete quarantined duplicates once they are old enough |
| `adopt` | after changing servers: take over what the earlier ledger quarantined |
| `file` | move and rename files to match your folder template |
| `captions` | match loose subtitle files to their videos |
| `identify` | link scenes to a stash-box, only when you ask |
| `groups` | list, review side by side, confirm or dismiss duplicate groups |
| `refresh` | keep details, performers, studios and tags in step with the stash-boxes, once or every month |
| `status` | summarize the library and what can be reclaimed |
| `audit` | report wrong-looking details and damaged files; `audit fix` corrects the details you pick |
| `log` | show every change Custodian has made |
| `doctor` | check the setup |
| `config` | create, show and check the config file |

`custodian <command> --help` lists each command's flags. All but `--commit` and `--yes`
can be [set in the config](MANUAL.md#commands-1).

## With an AI app

`custodian mcp` lets an AI app such as Claude Desktop explain your library: what the
groups are, why, and what to do next, with previews of what would change. It changes
nothing until you list what it may do in the config, and then it does what a preview
showed you. It can never delete. See [the manual](MANUAL.md#custodian-mcp) for the
setup, `mcp.allow` and `--hide-names`.

## Safety

- Nothing is deleted until you run `prune --commit`, and only for
  duplicates that were quarantined longer ago than `--age` (30 days by
  default).
- Before `apply` or `prune` writes anything, it takes a database backup and
  stops if it cannot.
- A copy that is shorter than the scene's real runtime is never kept over a
  complete one.
- `prune` checks that every keeper's file is still on disk before deleting
  its duplicates.
- Custodian never links a scene to a stash-box on its own: a wrong link would
  invent duplicates. Identification only happens when you run `identify`.
- Every change is written to a log you can read with `custodian log`.

## Documentation

- [MANUAL.md](MANUAL.md): every command in detail, the configuration
  reference, how the safety checks work, and what is different on Cove
- [internal/config/default.yaml](internal/config/default.yaml): the default
  config, with every setting explained
- [llm/](llm/README.md): a skill so Claude, Codex, Grok or a local model can run
  custodian for you
- [CONTRIBUTING.md](CONTRIBUTING.md): building, testing, and running the
  integration tests against a real Stash or Cove

## License

Copyright (C) 2026 Wasylq

Licensed under [GPL-3.0-only](LICENSE).
