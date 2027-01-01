package coveserver

import (
	"context"
	"errors"
	"fmt"
	"path"
	"time"

	"github.com/Anastylosis/Custodian/internal/server"
	cove "github.com/Anastylosis/cove-go"
)

var _ server.FollowsDisk = (*Server)(nil)

// smallestFollowed is the size from which Cove takes a file's fingerprint. A
// smaller one renamed on disk is imported as a new, empty video.
const smallestFollowed = 64 << 10

// followWait bounds the wait for one file's scan, which takes well under a
// second: Cove runs scans one after another, and after a long generate.
const followWait = 2 * time.Minute

// SmallestFollowed is smallestFollowed.
func (s *Server) SmallestFollowed() int64 { return smallestFollowed }

// FollowsInto refuses a folder outside the library, which a scan passes over.
func (s *Server) FollowsInto(ctx context.Context, dir string) (string, error) {
	roots, err := s.libraryRoots(ctx)
	if err != nil {
		return "", err
	}
	for _, r := range roots {
		if inside(dir, r) {
			return "", nil
		}
	}
	return fmt.Sprintf("%s is outside Cove's library folders", path.Clean(dir)), nil
}

// Follow scans to alone: a scan of its folder would also make a text item of
// every subtitle there.
func (s *Server) Follow(ctx context.Context, fileID, to string) error {
	id, err := intID("file", fileID)
	if err != nil {
		return err
	}
	if there, err := s.hasFileAt(ctx, id, to); err != nil || there {
		return err
	}
	err = s.scanOne(ctx, to)
	s.wroteFiles(id)
	if err != nil {
		return fmt.Errorf("cove: scanning %s: %w", to, err)
	}
	there, err := s.hasFileAt(ctx, id, to)
	if err == nil && !there {
		err = fmt.Errorf("cove: Cove looked at %s and did not recognise it as file %d (it puts off a file changed in the last minute)", to, id)
	}
	return err
}

// scanOne scans one file. A scan Cove did not get to in time is cancelled, so
// that it does not run after the caller has given up.
func (s *Server) scanOne(ctx context.Context, p string) error {
	job, err := s.c.StartScan(ctx, cove.ScanOptions{Paths: []string{p}})
	if err != nil {
		return err
	}
	wait, cancel := context.WithTimeout(ctx, s.followWait)
	defer cancel()
	_, err = s.c.WaitJob(wait, job, min(s.poll, 200*time.Millisecond))
	if err != nil && wait.Err() != nil {
		stop, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer done()
		if cerr := s.c.CancelJob(stop, job); cerr != nil {
			err = errors.Join(err, cerr)
		}
		return fmt.Errorf("%w: %w", server.ErrBusy, err)
	}
	return err
}

// hasFileAt reports whether Cove has file id at p.
func (s *Server) hasFileAt(ctx context.Context, id int, p string) (bool, error) {
	vs, err := s.c.FindAllVideos(ctx, cove.VideoFilter{PathIncludes: p}, nil)
	if err != nil {
		return false, fmt.Errorf("cove: looking for file %d: %w", id, err)
	}
	for i := range vs {
		for _, f := range vs[i].Files {
			if f.ID == id && f.Path == p {
				s.saw(&vs[i])
				return true, nil
			}
		}
	}
	return false, nil
}

// Recaption rescans the video that holds fileID.
func (s *Server) Recaption(ctx context.Context, fileID string) error {
	id, err := intID("file", fileID)
	if err != nil {
		return err
	}
	s.recent.mu.Lock()
	vid, known := s.recent.fileVideo[id]
	s.recent.mu.Unlock()
	if !known {
		return errors.New("cove: the video of file " + fileID + " is not known; scan its folder in Cove")
	}
	return s.rescanVideo(ctx, vid)
}
