package keeper

import "testing"

// plan's location rule must treat an earlier quarantine as apply does.
func TestR25PlanRanksOldQuarantineAsFiled(t *testing.T) {
	r := DefaultRules()
	r.QuarantineDir = "/data/_quarantine2"
	r.OldQuarantineDirs = []string{"/data/_quarantine"}
	if r.FiledPredicate()("/data/_quarantine/x.mp4") {
		t.Error("plan counts a file in the earlier quarantine /data/_quarantine as filed; apply refuses to keep it")
	}
}
