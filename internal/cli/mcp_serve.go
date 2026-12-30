package cli

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpStopWait is how long a closing server waits for the write in flight.
const mcpStopWait = 30 * time.Second

// serveMCP runs s until the app closes in or ctx ends, then stops the job that
// is running and waits for it to finish what it is on.
func serveMCP(ctx context.Context, s *mcp.Server, jobs *jobRegistry, in io.ReadCloser, out io.Writer, wait time.Duration) error {
	r := &endReader{ReadCloser: in, ended: make(chan struct{})}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ran := make(chan error, 1)
	go func() { ran <- s.Run(ctx, &mcp.IOTransport{Reader: r, Writer: openWriter{out}}) }()

	var err error
	returned := false
	select {
	case err = <-ran:
		returned = true
	case <-r.ended:
	case <-ctx.Done():
	}
	timeout := time.NewTimer(wait)
	defer timeout.Stop()
	idle := jobs.close()
	for !returned || idle != nil {
		select {
		case err = <-ran:
			returned = true
		case <-idle:
			idle = nil
			if !returned {
				cancel() // a call may still wait for a server that is silent
			}
		case <-timeout.C:
			return fmt.Errorf("work was still going on %s after the app closed; leaving it. `custodian log` shows what was being written as PENDING", wait)
		}
	}
	return err
}

// endReader says when reading ended, which the SDK tells only once every call
// has returned.
type endReader struct {
	io.ReadCloser
	once  sync.Once
	ended chan struct{}
}

func (r *endReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil {
		r.once.Do(func() { close(r.ended) })
	}
	return n, err
}

// openWriter keeps stdout open when the SDK is done with it.
type openWriter struct{ io.Writer }

func (openWriter) Close() error { return nil }
