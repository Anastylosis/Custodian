package coveserver

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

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
