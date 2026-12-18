package canonical

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

func TestFSSNeverMatchesOnAnEmptyTitleKey(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.json"),
		[]byte(`{"scenes":[{"title":"東京の夜","date":"2020-05-05","duration":600}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	src := &FSSSource{JSONDir: dir}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{
		{ID: "1", Title: "花子の休日", Date: "2024-01-01"},
		{ID: "2", Title: "4K", Date: "2023-01-01"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range got {
		t.Errorf("BUG: scene %s got canonical %.0fs from FSS row %q (matched_by %s)", c.SceneID, c.Duration, c.Title, c.MatchedBy)
	}
}
