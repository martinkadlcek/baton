package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
)

// Features are what baton-runner.service relies on in the binary it starts:
// the runner drops its inheritable and ambient capabilities at start, starts
// every run process as the agent user (SysProcAttr.Credential), and touches
// the agent user's files only through `baton runner helper`.
//
// "no-tools" is a run the runner starts with no tools at all (the autopilot's reviewer); Baton asks
// for it before it sends such a run (OpAlive answers the list) and refuses a result that does not
// confirm it, so a runner from before it can never review a change with tools.
//
// "agent-tools" (T-74): the runner validates a run's grant of Baton's per-run MCP server and hands it to
// Claude and Codex (the token in the agent's environment only).
//
// "plugin-tools" (T-114): the grant may name tools of plugins (p_...).
//
// "run-log" (T-84): the runner answers a bounded, read-only read of a run's agent.log by run id (OpLog).
var Features = []string{"drop-inheritable-caps", "agent-credential", "runner-helper", "no-tools", "egress", "agent-tools", "run-log", "plugin-tools"}

// CheckFeatures is `baton runner --check-features`: the unit's
// ExecStartPre, and deploy.sh's check of baton.new and baton.prev. Every
// earlier `baton runner` rejects the flag before doing anything (exit 2),
// so a binary that would hand CAP_SETUID and CAP_SETGID on to its agents
// never starts under the unit. On Linux it also drops this process's
// inheritable and ambient capabilities as the runner does and checks that
// none is left.
func CheckFeatures(w io.Writer) error {
	if runtime.GOOS == "linux" {
		if err := DropInheritableCaps(); err != nil {
			return err
		}
		status, err := os.ReadFile("/proc/self/status")
		if err != nil {
			return fmt.Errorf("runner: read /proc/self/status: %w", err)
		}
		if err := capsDropped(status); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "baton runner features: %s\n", strings.Join(Features, " "))
	return err
}

// capsDropped checks a /proc/<pid>/status after DropInheritableCaps: the
// inheritable and ambient sets are empty, so no child keeps a capability.
func capsDropped(status []byte) error {
	seen := 0
	for _, l := range strings.Split(string(status), "\n") {
		k, v, ok := strings.Cut(l, ":")
		if !ok || (k != "CapInh" && k != "CapAmb") {
			continue
		}
		seen++
		if v = strings.TrimSpace(v); strings.Trim(v, "0") != "" {
			return fmt.Errorf("runner: %s is %s after dropping the inheritable and ambient capabilities", k, v)
		}
	}
	if seen != 2 {
		return errors.New("runner: /proc/self/status shows no CapInh and CapAmb")
	}
	return nil
}
