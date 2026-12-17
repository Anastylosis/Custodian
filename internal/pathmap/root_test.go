package pathmap

import "testing"

func TestARootPrefixCoversEverything(t *testing.T) {
	m, err := New([]Rule{{StashPrefix: "/", LocalPrefix: "/mnt/nas"}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := m.ToLocal("/data/x.mp4"); err != nil || got != "/mnt/nas/data/x.mp4" {
		t.Errorf("ToLocal = %q, %v", got, err)
	}
	if got, err := m.ToStash("/mnt/nas/data/a.mp4"); err != nil || got != "/data/a.mp4" {
		t.Errorf("ToStash = %q, %v", got, err)
	}
}
