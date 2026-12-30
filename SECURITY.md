# Security Policy

## Credentials

Custodian handles credentials in two places:

- **Stash API key** — authenticates against your Stash instance
- **SSH credentials** — if `sidecars.ssh` is configured (moving subtitle
  files when Stash and custodian do not share a filesystem), a private key
  file, key passphrase and/or password

### Best practices

- Set the Stash API key via the environment variable named in `stash.api_key_env`
  instead of putting it directly in `config.yaml`. Config files on disk are
  readable by any process running as your user.
- Never commit `config.yaml` to version control.
- SSH passphrases and passwords are read from environment variables
  (`sidecars.ssh.passphrase_env` / `password_env`), never stored in config.
- Custodian rejects a changed host key on an already-known SSH host
  regardless of `accept_new_host_key`; that setting only affects first
  contact with an unrecognized host.

## Network

Custodian makes outbound requests to:

- Your Stash instance (GraphQL, default `localhost:9999`)
- The SSH host in `sidecars.ssh`, if configured

No data is sent to any analytics service, or any other third party.
stash-box lookups (the orphan-linking workflow) are proxied through your
Stash instance's own configured stash-box endpoints; custodian itself never
holds a stash-box API key.

`custodian mcp` opens no port and only answers the app that started it. What it
answers goes wherever that app sends it, which for a cloud AI means its provider;
`--hide-names` keeps file names, folders and titles out. It never answers with a
credential.

An AI can be talked into things by a text it reads, such as a scene's title. So what
`custodian mcp` can change does not hang on the AI's judgement alone:

- Without `mcp.allow` in the config it has no tool that writes to the ledger, the
  media server or a file.
- With it, a tool that touches the library takes only the id of a preview. What
  happens is what that preview listed, with every check of the command line.
- No tool deletes, and none takes a path, URL, server or an option that skips a check.

It cannot know whether you have said yes: that question is the app's. Keep the app
asking before it calls a tool that is not read-only.

## Untrusted input and mutation safety

Custodian mutates a Stash library: it merges duplicate scenes, deletes files,
and moves/renames files (including subtitle sidecars) via a local or SSH
filesystem backend. Unlike a scraper, it does not fetch attacker-controlled
web content — the data it acts on is Stash's own GraphQL responses (scene
metadata, file paths, perceptual hashes). Two things keep a bad match or a
malformed record from turning into data loss:

- **Every destructive action is dry-run by default.** `apply` requires both
  `--commit` and an interactive `YES` confirmation; `--yes` bypasses the
  prompt only for scripted use.
- **Decisions are persisted to a local SQLite cache** before anything is
  applied, so a review pass can inspect exactly what will change before it
  happens.

`sidecars.path_map` translates paths Stash reports into paths custodian can
reach; get it wrong and moves will fail loudly (unreachable path) rather than
writing to the wrong location silently, since the backend is only ever handed
a path it was explicitly told is reachable.

## Reporting a vulnerability

If you find a security issue, please open a GitHub issue or email the
maintainer directly. There is no bug bounty program.
