// Package confirm provides the interactive YES prompt used by custodian's
// destructive --commit actions (scenes apply --action merge, future
// scenes apply --action delete, files apply --commit).
//
// The protection is intentionally annoying: the user must type the literal
// string "YES" verbatim, with no shortcut, to proceed. The --yes flag
// short-circuits the prompt for scripted/cron use, but is independent of
// --commit, so a single typo cannot trigger destruction.
package confirm

import (
	"bufio"
	"fmt"
	"io"
	"strings"

	"github.com/Anastylosis/shared/bytesize"
)

// Summary describes what's about to happen, used in the prompt header.
type Summary struct {
	Action           string // e.g. "merge"
	Server           string // "Cove"; empty means Stash
	GroupCount       int
	SceneCount       int
	ReclaimableBytes int64
	// Limit, when set below GroupCount, means the run acts on at most Limit
	// of the groups counted, chosen as it goes: held ones are passed over.
	Limit int
	// ScenesOnly leaves out the groups and bytes, for a run that has none.
	ScenesOnly bool
	// EntryCount, when set, is all a run has: videos, performers, studios and
	// tags it changes, and MakeCount those it makes.
	EntryCount, MakeCount int
}

// PromptYES displays the summary and reads from in. Returns true only when
// the user types exactly "YES" followed by a newline.
//
// If autoYes is true the prompt and stdin are skipped entirely; the summary
// is still printed to out so the user (or log) sees what was committed.
//
// in may be nil if autoYes is true; otherwise it must be non-nil. out is
// always required.
func PromptYES(in io.Reader, out io.Writer, s Summary, autoYes bool) (bool, error) {
	if out == nil {
		return false, fmt.Errorf("confirm: out is nil")
	}

	header := formatSummary(s)
	if _, err := io.WriteString(out, header); err != nil {
		return false, err
	}

	if autoYes {
		_, err := io.WriteString(out, "\n--yes flag set, proceeding without prompt.\n")
		return true, err
	}

	if in == nil {
		return false, fmt.Errorf("confirm: in is nil and autoYes is false")
	}

	if _, err := io.WriteString(out, "\nType YES (uppercase) to proceed, anything else to abort: "); err != nil {
		return false, err
	}

	reader := bufio.NewReader(in)
	line, err := reader.ReadString('\n')
	if err != nil && err != io.EOF {
		return false, err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "YES" {
		_, _ = io.WriteString(out, "Confirmed.\n")
		return true, nil
	}
	_, _ = io.WriteString(out, "Aborted (input was not exactly \"YES\").\n")
	return false, nil
}

// formatSummary builds the human-readable header. Pulled out for testing.
func formatSummary(s Summary) string {
	var b strings.Builder
	b.WriteString("\n")
	b.WriteString("================================================================\n")
	server := s.Server
	if server == "" {
		server = "Stash"
	}
	fmt.Fprintf(&b, "  ABOUT TO %s — this will mutate your %s library.\n", strings.ToUpper(s.Action), server)
	b.WriteString("================================================================\n")
	if s.EntryCount > 0 {
		fmt.Fprintf(&b, "  Entries affected:   %d\n", s.EntryCount)
		if s.MakeCount > 0 {
			fmt.Fprintf(&b, "  Entries made:       %d\n", s.MakeCount)
		}
		b.WriteString("================================================================\n")
		return b.String()
	}
	if s.ScenesOnly {
		fmt.Fprintf(&b, "  Scenes affected:    %d\n", s.SceneCount)
		b.WriteString("================================================================\n")
		return b.String()
	}
	fmt.Fprintf(&b, "  Groups affected:    %d\n", s.GroupCount)
	fmt.Fprintf(&b, "  Scenes affected:    %d\n", s.SceneCount)
	fmt.Fprintf(&b, "  Reclaimable bytes:  %s (%d bytes)\n", HumanBytes(s.ReclaimableBytes), s.ReclaimableBytes)
	if s.Limit > 0 && s.Limit < s.GroupCount {
		fmt.Fprintf(&b, "  --limit %d: at most %d of these groups, the first that can be acted on;\n", s.Limit, s.Limit)
		b.WriteString("  the counts above are for all of them.\n")
	}
	b.WriteString("================================================================\n")
	return b.String()
}

// HumanBytes formats a byte count in binary units.
func HumanBytes(n int64) string { return bytesize.Decimals(n, 2) }
