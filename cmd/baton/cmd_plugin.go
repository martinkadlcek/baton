package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"baton/internal/plugins"
)

func init() {
	register("plugin", "for authors of plugins: new <folder> [--kind tools|trigger|channel|skill|routine], check <folder> [--run]", cmdPlugin)
}

const pluginUsage = `usage: baton plugin new <folder> [--kind tools|trigger|channel|skill|routine]
       baton plugin check <folder> [--run]`

// cmdPlugin helps the author of a plugin; it needs no server and touches no state of Baton's.
func cmdPlugin(args []string, out io.Writer) int {
	usage := func() int { _, _ = fmt.Fprintln(os.Stderr, pluginUsage); return 2 }
	if len(args) == 0 {
		return usage()
	}
	fl := flag.NewFlagSet("plugin "+args[0], flag.ContinueOnError)
	kind := fl.String("kind", "tools", "what the example does: "+strings.Join(plugins.ScaffoldKinds, ", "))
	start := fl.Bool("run", false, "start its programs once, on this machine and without Baton's sandbox")
	rest := args[1:]
	dir := ""
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		dir, rest = rest[0], rest[1:]
	}
	if err := fl.Parse(rest); err != nil {
		return 2
	}
	if dir == "" && fl.NArg() == 1 {
		dir = fl.Arg(0)
	} else if fl.NArg() > 0 {
		return usage()
	}
	if dir == "" {
		return usage()
	}
	var err error
	switch args[0] {
	case "new":
		if err = plugins.Scaffold(dir, *kind); err == nil {
			_, _ = fmt.Fprintf(out, "Wrote %s. Next: baton plugin check %s --run\n", dir, dir)
		}
	case "check":
		err = checkPlugin(dir, *start, out)
	default:
		return usage()
	}
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "baton plugin:", err)
		return 1
	}
	return 0
}

func checkPlugin(dir string, start bool, out io.Writer) error {
	say := func(format string, a ...any) { _, _ = fmt.Fprintf(out, format+"\n", a...) }
	pkg, err := plugins.ReadFolder(dir)
	if err != nil {
		return err
	}
	m := pkg.Manifest
	say("%s %s: %s", m.Name, m.Version, m.Description)
	hosts := "nothing"
	if len(m.Network.Hosts) > 0 {
		hosts = strings.Join(m.Network.Hosts, ", ")
	}
	say("  may reach: %s", hosts)
	for _, s := range m.Secrets {
		say("  key: %s", s.Name)
	}
	for _, s := range m.Settings {
		say("  setting: %s", s.Name)
	}
	for _, x := range m.MCP {
		say("  tools: %s%s", strings.Join(x.Command, " "), x.URL)
	}
	for _, x := range m.Triggers {
		say("  proposes tasks: %s, every %s", strings.Join(x.Command, " "), x.Every)
	}
	for _, x := range m.Channels {
		say("  carries notifications: %s", strings.Join(x.Command, " "))
	}
	skills, err := plugins.PackageSkills(pkg)
	if err != nil {
		return err
	}
	for _, s := range skills {
		say("  skill: %s, %d file(s): %s", s.Name, len(s.Files), s.Description)
		if len(s.LeftOut) > 0 {
			say("    agents do not get (not text, or too large): %s", strings.Join(s.LeftOut, ", "))
		}
	}
	for _, r := range m.Routines {
		say("  routine template: %s (%s, %s)", r.Name, r.Kind, r.Repeat)
	}
	runs := m.Program() || m.Remote()
	if !start || !runs {
		say("The folder is a valid plugin.")
		if runs {
			say("Nothing was started; --run starts it once, on this machine and without Baton's sandbox.")
		}
		return nil
	}
	say("Starting it on this machine, without Baton's sandbox...")
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, plugins.TryLimit)
	defer cancel()
	t, err := plugins.Try(ctx, pkg, os.Getenv)
	if err != nil {
		return err
	}
	for _, x := range t.Tools {
		say("  tool: %s", x.Name)
	}
	if len(m.Triggers) > 0 {
		say("  it would propose %d task(s)", len(t.Tasks))
		for _, x := range t.Tasks {
			say("    %s", x.Title)
		}
	}
	if t.Sent {
		say("  the channel took a test message")
	}
	say("It works. On a server it also has to work inside the sandbox (docs/plugins.md, Write one).")
	return nil
}
