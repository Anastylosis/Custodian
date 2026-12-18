package sidecar

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

func mountTree(t *testing.T) string {
	root := t.TempDir()
	for _, d := range []string{"data/nas1", "data/nas2"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "data/nas2/x.mp4"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return root // data/nas1 is an empty mount point: share not mounted
}

func TestAnEmptyMountPointIsNeverReadAsListed(t *testing.T) {
	root := mountTree(t)
	mp, _ := pathmap.New(nil)
	mv, _ := NewMover(vfs.NewLocal(), mp, nil)
	seen, err := mv.FolderListed(context.Background(), filepath.Join(root, "data/nas1/1.en.srt"))
	if seen || err != nil {
		t.Errorf("seen=%v err=%v; an empty folder beside a listing sibling is not proof the share is there", seen, err)
	}
}
