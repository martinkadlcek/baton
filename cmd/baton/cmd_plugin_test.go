package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestPluginCommand(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "my-guide")
	run := func(want int, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if got := cmdPlugin(args, &out); got != want {
			t.Errorf("baton plugin %v: exit %d, want %d (%s)", args, got, want, out.String())
		}
		return out.String()
	}
	run(2)
	run(2, "new")
	run(2, "remove", dir)
	run(2, "check", dir, "more")
	run(1, "check", dir)
	run(1, "new", dir, "--kind", "engine")
	run(0, "new", dir, "--kind", "skill")
	run(1, "new", dir, "--kind", "skill")
	if out := run(0, "check", "--run", dir); !strings.Contains(out, "skill: my-guide, 1 file(s)") || !strings.Contains(out, "valid plugin") || strings.Contains(out, "Starting") {
		t.Errorf("check said: %s", out)
	}
	if out := run(0, "check", "../../examples/plugins/pushover"); !strings.Contains(out, "key: PUSHOVER_TOKEN") || !strings.Contains(out, "Nothing was started") {
		t.Errorf("check said: %s", out)
	}
}
