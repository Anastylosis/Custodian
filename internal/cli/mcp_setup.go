package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
)

// setupFlags are the flags a command needs in a terminal to mean the config and
// ledger this server uses, and the ledger's full path. A file found in the
// folder the app started custodian in needs one too: a terminal is elsewhere.
func setupFlags(configFlag, configPath, ledgerFlag string) (flags, ledgerPath string, err error) {
	ledgerPath = ledgerFlag
	if ledgerPath == "" {
		ledgerPath = config.DefaultLedgerPath()
	}
	if configFlag != "" || !filepath.IsAbs(configPath) {
		full, err := filepath.Abs(configPath)
		if err != nil {
			return "", "", err
		}
		if _, err := os.Stat(full); err == nil {
			flags += " --config " + quoteArg(full)
		}
	}
	full, err := filepath.Abs(ledgerPath)
	if err != nil {
		return "", "", err
	}
	if ledgerFlag != "" || !filepath.IsAbs(ledgerPath) {
		flags += " --ledger " + quoteArg(full)
	}
	return flags, full, nil
}

var plainArg = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// quoteArg writes an argument the way this system's shell takes it.
func quoteArg(s string) string {
	switch {
	case runtime.GOOS == "windows":
		if plainArg.MatchString(strings.ReplaceAll(s, `\`, "/")) {
			return s
		}
		// A backslash before the closing quote would escape it.
		end := len(s) - len(strings.TrimRight(s, `\`))
		return `"` + s + strings.Repeat(`\`, end) + `"`
	case plainArg.MatchString(s):
		return s
	default:
		return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
}

// command is a command as the person can run it. With names hidden the paths
// stay out, and ownPathsNote says so.
func (m *mcpServer) command(c string) string {
	if m.hideNames {
		return c
	}
	return c + m.flags
}

// server is the one client all calls share: Cove takes only so many logins.
func (m *mcpServer) server() (server.Server, error) {
	m.clientMu.Lock()
	defer m.clientMu.Unlock()
	if m.client == nil {
		c, err := m.connect(m.cfg)
		if err != nil {
			return nil, err
		}
		m.client = c
	}
	if r, ok := m.client.(server.Refresher); ok {
		r.Refresh()
	}
	return m.client, nil
}

// scratch is a copy of the ledger for a preview.
func (m *mcpServer) scratch(ctx context.Context) (*ledger.Ledger, error) {
	l, err := m.open() // refuses what a copy would hide
	if err != nil {
		return nil, err
	}
	_ = l.Close()
	return ledger.Scratch(ctx, m.ledger)
}

// forWriting opens the ledger for a job that writes, under the lock every
// writing command takes. Only a sync creates one.
func (m *mcpServer) forWriting(create bool) (*ledger.Ledger, func(), error) {
	switch l, err := m.open(); {
	case err == nil:
		_ = l.Close()
	case create && errors.Is(err, errNoLedger):
		if err := config.EnsureDir(m.ledger); err != nil {
			return nil, nil, err
		}
	default:
		return nil, nil, err
	}
	release, err := ledger.Lock(m.ledger)
	if err != nil {
		return nil, nil, err
	}
	l, err := ledger.Open(m.ledger)
	if err != nil {
		release()
		return nil, nil, err
	}
	done := func() { _ = l.Close(); release() }
	if err := checkServer(l, m.cfg, true); err != nil {
		done()
		return nil, nil, err
	}
	return l, done, nil
}
