package vfs

import "testing"

// NewTestSSH hands the external test package an SSH backend wired to the
// in-process SFTP server, so packages built on vfs (sidecar) can be exercised
// over the real wire protocol without importing them here — that would be an
// import cycle.
func NewTestSSH(t *testing.T) *SSH { return newTestSSH(t) }
