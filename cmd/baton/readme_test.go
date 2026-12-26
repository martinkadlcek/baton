package main

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

const (
	readmeFile = "README.md"
	manualFile = "docs/manual.md"
	serverFile = "docs/server.md"
)

func readDoc(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(name)))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return string(b)
}

func TestDocsHaveRequiredSections(t *testing.T) {
	for file, heads := range map[string][]string{
		readmeFile: {"# Baton", "## Why Baton", "## Try it", "## How it runs", "## Documentation", "## Safety", "## Contributing", "## License"},
		manualFile: {"## Requirements", "## Install", "## Run", "## Commands", "## Configuration", "## Engines", "## Safety", "## Development"},
		serverFile: {"## Ask (server role)", "## Telegram (server role)", "## Autopilot (server role)"},
	} {
		doc := "\n" + readDoc(t, file)
		for _, h := range heads {
			if !strings.Contains(doc, "\n"+h+"\n") {
				t.Errorf("%s is missing the heading %q", file, h)
			}
		}
	}
}

// The README is one page: reference text belongs in the manual.
func TestREADMEStaysShort(t *testing.T) {
	if n := strings.Count(readDoc(t, readmeFile), "\n"); n > 130 {
		t.Errorf("README.md has %d lines, at most 130: move reference text to %s or %s", n, manualFile, serverFile)
	}
}

var docLink = regexp.MustCompile(`\]\(([^)\s]+)\)`)

func TestDocLinksExist(t *testing.T) {
	for _, file := range []string{readmeFile, manualFile, serverFile} {
		for _, m := range docLink.FindAllStringSubmatch(readDoc(t, file), -1) {
			target, _, _ := strings.Cut(m[1], "#")
			if target == "" || strings.Contains(target, "://") {
				continue
			}
			if _, err := os.Stat(filepath.Join("..", "..", filepath.Dir(filepath.FromSlash(file)), filepath.FromSlash(target))); err != nil {
				t.Errorf("%s links to %s: %v", file, m[1], err)
			}
		}
	}
}

func TestManualDocumentsEveryCommand(t *testing.T) {
	doc := readDoc(t, manualFile)
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if !strings.Contains(doc, "`baton "+n) {
			t.Errorf("%s does not document the command `baton %s`", manualFile, n)
		}
	}
}

func TestDocsKeyFacts(t *testing.T) {
	doc := readDoc(t, readmeFile) + readDoc(t, manualFile)
	for _, want := range []string{
		"127.0.0.1:7420",
		"make check",
		"make ui",
		"install.sh",
		"BACKLOG.md",
		"~/.config/baton/config.toml",
		"never pushes",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("README.md and the manual do not mention %q", want)
		}
	}
}
