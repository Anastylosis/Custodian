package coveserver

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSceneSheet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") != "Bearer tok":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/api/stream/video/7/sprite", r.URL.Path == "/api/stream/video/9/sprite":
			_, _ = w.Write([]byte("sheet"))
		case r.URL.Path == "/api/stream/video/7/vtt/thumbs":
			_, _ = w.Write([]byte("index"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	s := New(Options{URL: srv.URL, APIToken: "tok"})

	var sheet, index bytes.Buffer
	if err := s.SceneSheet(t.Context(), "7", &sheet, &index); err != nil || sheet.String() != "sheet" || index.String() != "index" {
		t.Errorf("SceneSheet = %v, %q, %q", err, sheet.String(), index.String())
	}
	for _, id := range []string{"8", "9", "x"} {
		if err := s.SceneSheet(t.Context(), id, &sheet, &index); err == nil {
			t.Errorf("SceneSheet(%s) = nil error", id)
		}
	}
}

func TestSceneCover(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/stream/video/7/screenshot" || r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("jpeg"))
	}))
	defer srv.Close()
	s := New(Options{URL: srv.URL, APIToken: "tok"})

	var b bytes.Buffer
	ct, err := s.SceneCover(context.Background(), "7", &b)
	if err != nil || ct != "image/jpeg" || b.String() != "jpeg" {
		t.Errorf("SceneCover = %q, %v, body %q", ct, err, b.String())
	}
	for _, id := range []string{"8", "x"} {
		if _, err := s.SceneCover(context.Background(), id, &b); err == nil {
			t.Errorf("SceneCover(%s) = nil error", id)
		}
	}
}
