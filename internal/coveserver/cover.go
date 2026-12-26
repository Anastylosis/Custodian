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
	m, err := s.c.OpenMedia(ctx, cove.MediaScreenshot(n, nil), 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = m.Close() }()
	_, err = io.Copy(w, m)
	return m.ContentType, err
}
