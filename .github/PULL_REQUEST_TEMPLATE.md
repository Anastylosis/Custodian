## What

<!-- One or two sentences: what does this change do? -->

## Why

<!-- The problem it solves or the behavior it fixes. Link issues. -->

## Checklist

- [ ] `go test -race ./...` passes with no network
- [ ] `golangci-lint run` clean
- [ ] A new write to the server or the disk needs `--commit`, is logged, and can be undone
- [ ] Docs updated if behavior changed (README, MANUAL.md)
