// Package vfs is the narrow filesystem interface custodian needs in order
// to move sidecar files.
//
// Everything else in the tool mutates through Stash's GraphQL API and touches
// no files. Sidecars are the one exception, and they are forced: Stash does not
// index subtitles as files, so they have no file ID and moveFiles cannot move
// them. See package sidecar for the full explanation.
//
// The interface is deliberately tiny — list, exists, rename, mkdir — so that a
// local mount, a Windows share and an SSH connection can all satisfy it, and so
// the planning logic can be tested against an in-memory implementation.
//
// Paths passed to an FS are always backend-native: already translated through
// pathmap. Implementations must not apply path/filepath, whose separator
// follows the machine running the tool rather than the one holding the files.
package vfs

import (
	"context"
	"errors"
	"io"
)

// ErrNotExist is returned by Rename when the source is missing.
var ErrNotExist = errors.New("vfs: file does not exist")

// ErrExist is returned by Rename when the destination is already occupied.
// Sidecar moves never overwrite: clobbering a subtitle is unrecoverable,
// whereas leaving one behind is not.
var ErrExist = errors.New("vfs: destination already exists")

// ErrBackendDown is returned when the backend itself has gone away — a dropped
// SSH connection — as opposed to one path failing on a healthy backend.
//
// The distinction is what a long run needs. Callers deliberately note a
// per-file error and carry on, because one unreadable directory is not worth
// stopping a reclaim for. A dead connection fails every call after it the same
// way, so carrying on moves or deletes each remaining video with its subtitles
// left behind. No backend reconnects: once down, it stays down, and a caller
// that sees this must stop before it mutates another video.
var ErrBackendDown = errors.New("vfs: backend is down")

// NameKeeper is an FS whose Rename moves a file but cannot change its name
// (Cove). A caller asks before a move that would.
type NameKeeper interface {
	KeepsNames() bool
}

// VideoRenamer is an FS that can rename a video: RenameOnly is Rename without
// its fallback, so a file is never copied from one disk to another.
type VideoRenamer interface {
	RenameOnly(ctx context.Context, src, dst string) error
}

// Entry is one directory entry.
type Entry struct {
	Name  string
	IsDir bool
	Size  int64
	// Link: the entry is a symlink, so Size is the link's own, not its target's.
	Link bool
}

// File is an open file that can be read anywhere.
type File interface {
	io.ReadSeekCloser
	io.ReaderAt
}

// FS is the minimum filesystem surface needed to relocate sidecar files and
// to scan a folder of loose subtitles.
type FS interface {
	// ReadDir returns the entries in dir. A missing directory returns an empty
	// slice and no error — callers treat "no directory" and "nothing here"
	// identically.
	ReadDir(ctx context.Context, dir string) ([]Entry, error)

	// Open returns the contents of a file for reading. The caller closes it.
	// It is a File too, which a command that reads here and there asks for.
	Open(ctx context.Context, path string) (io.ReadCloser, error)

	// Create opens path for writing, truncating any existing file. The caller
	// closes it. Needed to write a file onto a DIFFERENT backend than the one
	// it was read from.
	Create(ctx context.Context, path string) (io.WriteCloser, error)

	// Remove deletes a file. Used to drop the source after a cross-backend
	// move has been completed and verified.
	Remove(ctx context.Context, path string) error

	// Exists reports whether path exists.
	Exists(ctx context.Context, path string) (bool, error)

	// MkdirAll creates dir and any missing parents.
	MkdirAll(ctx context.Context, dir string) error

	// Rename moves src to dst. It must fail with ErrExist rather than
	// overwrite, and should fall back to copy+delete when src and dst live on
	// different filesystems (common when a library spans mounts).
	Rename(ctx context.Context, src, dst string) error

	// Describe returns a short human-readable description of the backend,
	// used in diagnostics: "local filesystem", "ssh://user@host".
	Describe() string

	// Close releases any resources (SSH connections). Safe to call on a
	// backend that holds none.
	Close() error
}
