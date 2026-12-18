// Command custodian-fs-plugin is the exec half of the custodian-fs Stash
// plugin: a static binary Stash runs on the server, one process per
// operation, so custodian can reach subtitle sidecars with neither a mount nor
// an SSH account.
//
// Everything it does, and everything it refuses to do, lives in package
// fsplugin. This file is only the plumbing: stdin and stdout are the RPC
// channel and must carry nothing else, stderr is Stash's log.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/Anastylosis/Custodian/internal/fsplugin"
)

func main() {
	os.Exit(run(os.Stdin, os.Stdout, os.Stderr))
}

func run(in io.Reader, out, errOut io.Writer) int {
	if err := fsplugin.Serve(in, out, &fsplugin.Runner{Log: errOut}); err != nil {
		// Nothing is listening on the RPC channel any more; stderr with the
		// error control prefix is the only voice left.
		_, _ = fmt.Fprintf(errOut, "\x01e\x02custodian-fs plugin: %v\n", err)
		return 1
	}
	return 0
}
