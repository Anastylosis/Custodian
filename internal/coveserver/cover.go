package coveserver

import (
	"context"
	"fmt"
	"io"
	"strconv"

	cove "github.com/Anastylosis/cove-go"
)

// SceneCover writes a video's cover to w and returns its content type.
func (s *Server) SceneCover(ctx context.Context, id string, w io.Writer) (string, error) {
	n, err := strconv.Atoi(id)
	if err != nil {
		return "", fmt.Errorf("cove: %q is not a video id", id)
	}
	return s.copyMedia(ctx, cove.MediaScreenshot(n, nil), w)
}

// SceneSheet writes the sheet of small frames a video's seek bar uses, and the
// index that says which is which. Neither exists until Cove generated it.
func (s *Server) SceneSheet(ctx context.Context, id string, sheet, index io.Writer) error {
	n, err := strconv.Atoi(id)
	if err != nil {
		return fmt.Errorf("cove: %q is not a video id", id)
	}
	if _, err := s.copyMedia(ctx, cove.MediaSprite(n), sheet); err != nil {
		return err
	}
	_, err = s.copyMedia(ctx, cove.MediaSpriteVTT(n), index)
	return err
}

func (s *Server) copyMedia(ctx context.Context, what cove.Media, w io.Writer) (string, error) {
	m, err := s.c.OpenMedia(ctx, what, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = m.Close() }()
	_, err = io.Copy(w, m)
	return m.ContentType, err
}
