package coveserver

import (
	"context"
	"path"
	"sync"
	"time"

	cove "github.com/Anastylosis/cove-go"
)

// recent remembers which videos this Server wrote and when, so that a read
// of one comes after Cove's one-second read cache has let the write through,
// and which video each file it has seen belongs to, for writes that name a
// file only.
type recent struct {
	mu        sync.Mutex
	at        map[int]time.Time
	fileVideo map[int]int
	// captions holds, per video read, its caption file names by folder.
	captions map[int]map[string][]string
}

// wrote marks videos as just written.
func (s *Server) wrote(videoIDs ...int) {
	s.recent.mu.Lock()
	defer s.recent.mu.Unlock()
	if s.recent.at == nil {
		s.recent.at = map[int]time.Time{}
	}
	now := time.Now()
	for id, t := range s.recent.at {
		if now.Sub(t) > s.staleWait {
			delete(s.recent.at, id)
		}
	}
	for _, id := range videoIDs {
		s.recent.at[id] = now
		delete(s.recent.captions, id)
	}
}

// keepCaptions remembers v's caption names, and returns those of its files
// in dir.
func (s *Server) keepCaptions(v *cove.Video, dir string) []string {
	by := map[string][]string{}
	for _, f := range v.Files {
		d := path.Dir(f.Path)
		for _, c := range f.Captions {
			if name := path.Base(c.Filename); name != "" && name != "." {
				by[d] = append(by[d], name)
			}
		}
	}
	s.recent.mu.Lock()
	defer s.recent.mu.Unlock()
	if s.recent.captions == nil {
		s.recent.captions = map[int]map[string][]string{}
	}
	s.recent.captions[v.ID] = by
	return by[dir]
}

// captionsOf is video id's caption names in dir, when it has been read since
// this Server last wrote it.
func (s *Server) captionsOf(id int, dir string) ([]string, bool) {
	s.recent.mu.Lock()
	defer s.recent.mu.Unlock()
	by, ok := s.recent.captions[id]
	return by[dir], ok
}

// Refresh forgets the caption names read so far: for a Server that lives longer
// than one command, others may have changed them since.
func (s *Server) Refresh() {
	s.recent.mu.Lock()
	defer s.recent.mu.Unlock()
	s.recent.captions = nil
}

// wroteFiles marks the videos holding these files, as far as reads told.
func (s *Server) wroteFiles(fileIDs ...int) {
	s.recent.mu.Lock()
	var vids []int
	for _, f := range fileIDs {
		if v, ok := s.recent.fileVideo[f]; ok {
			vids = append(vids, v)
		}
	}
	s.recent.mu.Unlock()
	s.wrote(vids...)
}

func (s *Server) saw(v *cove.Video) {
	s.recent.mu.Lock()
	defer s.recent.mu.Unlock()
	if s.recent.fileVideo == nil {
		s.recent.fileVideo = map[int]int{}
	}
	for _, f := range v.Files {
		s.recent.fileVideo[f.ID] = v.ID
	}
}

// settle waits until a write to video id, if any, is older than Cove's cache.
func (s *Server) settle(ctx context.Context, id int) error {
	s.recent.mu.Lock()
	t, ok := s.recent.at[id]
	s.recent.mu.Unlock()
	if !ok {
		return nil
	}
	d := time.Until(t.Add(s.staleWait))
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// getVideo reads a video once a recent write of this Server's to it shows.
func (s *Server) getVideo(ctx context.Context, id int) (*cove.Video, error) {
	if err := s.settle(ctx, id); err != nil {
		return nil, err
	}
	v, err := s.c.GetVideo(ctx, id)
	if err == nil {
		s.saw(v)
	}
	return v, err
}
