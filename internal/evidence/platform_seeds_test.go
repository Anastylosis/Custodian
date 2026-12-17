package evidence

import "runtime"

// platformSeeds trims a random-session test off Linux: the logic is the same
// everywhere and Linux runs it in full; Windows syncs each ledger to disk ~50x
// slower and would pass go test's 10-minute limit.
func platformSeeds(n int) int {
	if runtime.GOOS == "linux" {
		return n
	}
	return max(1, n/10)
}
