# custodian-fs Stash plugin

Lets `custodian` move, read and write **subtitle sidecar files** on the Stash
server through Stash's own API — no mount of the library on the machine
running custodian, and no SSH account on the server.

Why it is needed at all: Stash does not index subtitles as files, so they have
no file id and `moveFiles` cannot move them. Everything else custodian does
goes through GraphQL; sidecars are the one thing that has to touch the disk.
This plugin is the disk-touching part, run by Stash, next to the library.

It has no tasks, no settings and no UI. custodian calls it through the
`runPluginOperation` mutation; nothing else is expected to.

## What it will and will not do

`runPluginOperation` can be called by anyone holding the Stash API key, so the
plugin is written as a file-mutation endpoint on your server, and refuses
everything it does not have to allow:

1. **Absolute, clean paths only.** A path that is relative, or is not already
   in its simplest form (`..`, `.`, doubled or trailing separators), is
   refused — not tidied up and accepted.
2. **Only inside Stash's library paths.** The allowed roots are read from
   Stash's own configuration (Settings → Library) on every call. There is no
   setting here to widen them, and `/data` does not admit `/data2`.
3. **No escaping through symlinks.** Symlinks are resolved before the root
   check, so a link inside the library that points outside it leads nowhere;
   a path outside the library is refused even if a link there points in; and
   an operation whose target is itself a symlink is refused, except that
   `readdir`, `exists` and `mkdirall` accept a link to a folder inside the
   library, which is how Stash reports videos in a linked folder. (A library path that is
   itself a symlink is fine, as are links that stay inside.) The file itself
   is then opened through the library root (Go's `os.Root`), so a link
   swapped in after these checks still cannot lead out.
4. **Only subtitle sidecars.** `rename`, `remove`, `read` and `write` act only
   on regular files ending in `srt`, `ass`, `ssa`, `vtt`, `sub`, `idx` or
   `smi` (any case), plus custodian's own `<sidecar>.sj-partial` temporary.
   Never a video, never a directory. `mkdirall` only creates directories under
   a library path; `readdir` and `exists` only look.
5. **Nothing is overwritten.** `rename` and `write` fail with `exists` when the
   destination is occupied. Placement uses a hard link, which refuses an
   occupied name atomically; on filesystems without hard links it falls back
   to check-then-rename. Across filesystems `rename` copies to a temporary,
   verifies it, places it, and only then deletes the source. The one thing
   ever replaced is a leftover `.sj-partial` from an interrupted move.
6. **Small files only over the wire.** `read` and `write` are capped at
   16 MiB. `rename` is not — it happens on the server and carries no content,
   so a large VobSub `.sub` still moves.

Hard links are out of scope: a caption name hard-linked to another file is
that file, and is read or moved as one. Making one takes write access to the
library already.

Every change, and every refusal, is written to Stash's log (Settings → Logs),
changes at Info and refusals at Warning. File contents are never logged.

## Install by hand

The exec is a native binary: build it for the machine **Stash** runs on, which
is not necessarily the one running custodian.

```sh
# from the root of the Custodian repository
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags="-s -w" -o custodian-fs-plugin ./cmd/custodian-fs-plugin
```

(`GOARCH=arm64` for an ARM NAS; `GOOS=windows` and `-o custodian-fs-plugin.exe`
for a Windows Stash.)

Then, in Stash's plugins directory (`plugins_path` in Stash's `config.yml`,
by default `plugins/` beside that file — `/root/.stash/plugins` in the official
container):

```sh
mkdir -p <plugins dir>/custodian-fs
cp custodian-fs-plugin packaging/plugin/custodian-fs.yml <plugins dir>/custodian-fs/
chmod +x <plugins dir>/custodian-fs/custodian-fs-plugin
```

Keep the manifest's filename: Stash derives the plugin id from it, and
custodian asks for `custodian-fs`.

Finally Stash → **Settings → Plugins → Reload plugins**, and check that
**custodian-fs** is listed and enabled. If Stash runs in a container, the
library must be mounted **read-write** there for moves to work — a read-only
mount makes every change fail with an `io` error, which is the mount's doing
and not the plugin's.

## Configure custodian to use it

```yaml
sidecars:
  access: stash
  path_map: []   # must stay empty — the plugin already sees Stash's own paths
```

`sidecars.extensions`, if set, must stay the default list in `default.yaml`
(the seven types above): a narrower or wider one would only be half-honoured
by the plugin, so `custodian config validate` refuses the combination rather
than moving some sidecars and silently leaving others. `custodian doctor`
asks the plugin for its version and then for Stash's library roots before
anything else this mode needs, and tells a plugin that never answers (not
installed, disabled, wrong architecture) apart from one that answered an
incompatible protocol generation or cannot reach Stash's configuration. See MANUAL.md, "Stash-plugin access", for the full picture.

## Wire format

One call is one operation, chosen by the `op` argument:

| `op` | arguments | answers |
|---|---|---|
| `version` | — | `version`, `protocol` |
| `roots` | — | `size`: how many library roots Stash reported |
| `readdir` | `path` | `entries`: `[{name, is_dir, size}]` (a missing directory is an empty list) |
| `exists` | `path` | `exists` |
| `mkdirall` | `path` | — |
| `remove` | `path` | — (a missing file is not an error) |
| `rename` | `src`, `dst` | — |
| `read` | `path` | `content` (base64), `size` |
| `write` | `path`, `content` (base64) | `size` |

Every answer is an object with `ok`. When `ok` is false it carries a stable
`code` — `exists`, `not_exist`, `forbidden`, `too_large`, `bad_request`, `io`,
`roots` (the library roots could not be had, so nothing can succeed) —
and a human-readable `message`. Refusals are answers, never plugin errors, so
the code survives the trip through GraphQL.
