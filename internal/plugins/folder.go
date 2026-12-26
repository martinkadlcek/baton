package plugins

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"baton/internal/credentials"
	"baton/internal/gitenv"
	"baton/internal/safego"
	"baton/internal/state"
)

// What an author does before publishing (baton plugin check): read the folder as an install would, and run it.

// folderSource stands for a folder that is not published yet.
var folderSource = Source{Kind: KindGit, Ref: "https://example.com/not-published", Version: strings.Repeat("0", 40)}

// ReadFolder reads a plugin from a folder with the rules an install from git has.
func ReadFolder(dir string) (Package, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Package{}, err
	}
	defer func() { _ = root.Close() }()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	heads := map[string][]byte{}
	total, n := int64(0), 0
	skip := ignored(dir)
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case name == ".git":
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		case d.IsDir():
			if skip[name+"/"] {
				return fs.SkipDir
			}
			return nil
		case skip[name]:
			return nil
		case !d.Type().IsRegular():
			return fmt.Errorf("%q is a link or a special file; a plugin may hold only plain files", name)
		}
		if err := checkPath(name); err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if n++; n > MaxFiles {
			return fmt.Errorf("the plugin has more than %d files", MaxFiles)
		}
		if total += fi.Size(); total > MaxPackage {
			return fmt.Errorf("the plugin is larger than %d MB", MaxPackage>>20)
		}
		b, err := root.ReadFile(name)
		if err != nil {
			return err
		}
		if name == ManifestFile || name == SkillFile {
			heads[name] = b
		}
		mode := int64(0o644)
		if fi.Mode()&0o100 != 0 {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(b)), Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	})
	if err != nil {
		return Package{}, err
	}
	if err := tw.Close(); err != nil {
		return Package{}, err
	}
	return finish(folderSource, heads, buf.Bytes(), "at the top of "+dir)
}

// ignored are the files and folders (with a slash) of dir that a .gitignore names and an install so never sees.
// The folder may be a stranger's, and git runs programs a repository's configuration names. So git works from an
// empty repository of our own and never opens the folder's .git: it only reads names and .gitignore files.
func ignored(dir string) map[string]bool {
	out := map[string]bool{}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return out
	}
	top := dir // the .gitignore of the repository around the folder counts too
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			top = d
			break
		}
		if d == filepath.Dir(d) {
			break
		}
	}
	own, err := os.MkdirTemp("", "bp")
	if err != nil {
		return out
	}
	defer func() { _ = os.RemoveAll(own) }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.WaitDelay = dir, time.Second
		cmd.Env = append(gitenv.Environ(), "GIT_DIR="+own, "GIT_WORK_TREE="+top, "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=none", "GIT_TERMINAL_PROMPT=0")
		return cmd.Output()
	}
	if _, err := git("init", "-q", "--template="); err != nil {
		return out
	}
	b, err := git("-c", "core.fsmonitor=false", "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return out
	}
	for _, f := range strings.Split(string(b), "\x00") {
		if f != "" && f != "./" {
			out[f] = true
		}
	}
	return out
}

// PackageSkills are the skills of a package that is not installed.
func PackageSkills(pkg Package) ([]Skill, error) { return readSkills(pkg.Manifest, pkg.Files) }

// tryProject stands for the project a trigger looks at.
const tryProject = "try"

// Trial is what a plugin did when it was started once.
type Trial struct {
	Tools []Tool
	// Tasks are what the trigger would file.
	Tasks []Task
	// Sent: the channel took the test message.
	Sent bool
}

// Try starts every program of a package once, as Baton would: the same start, limits and network rules, but in this
// process's own account and without the sandbox. Keys and settings come from env by their names. Nothing is kept.
func Try(ctx context.Context, pkg Package, env func(string) string) (out Trial, err error) {
	dir, err := os.MkdirTemp("", "bp") // short: unix sockets live in it
	if err != nil {
		return out, err
	}
	defer func() { _ = removeAll(dir) }()
	db, err := state.Open(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		return out, err
	}
	defer func() { _ = db.Close() }()
	g, err := OpenGates(dir, 1)
	if err != nil {
		return out, err
	}
	defer g.Close()
	ln, err := net.Listen("unix", filepath.Join(dir, "1.sock"))
	if err != nil {
		return out, err
	}
	hctx, cancel := context.WithCancel(ctx)
	h := &Host{State: filepath.Join(dir, "slot"), Proxy: filepath.Join(dir, "1", "proxy.sock"), Path: os.Getenv("PATH")}
	if err := os.Mkdir(h.State, 0o700); err != nil {
		cancel()
		_ = ln.Close()
		return out, err
	}
	done := make(chan struct{})
	safego.Go("plugin trial", func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = h.Serve(hctx, c) // how it went comes back over c
		}
	})
	m := &Manager{Store: &Store{DB: db}, Creds: credentials.NewMemory(), Gates: g, Sockets: dir, Files: dir, Log: slog.New(slog.DiscardHandler),
		May: func(id string) bool { return id == tryProject }}
	defer func() { m.Close(); cancel(); _ = ln.Close(); <-done }()

	p, err := m.Install(pkg, "check")
	if err != nil {
		return out, err
	}
	var missing []string
	for _, s := range p.Manifest.Secrets {
		if v := env(s.Name); v == "" {
			missing = append(missing, s.Name)
		} else if err := m.SetKey(p, s.Name, v, "check"); err != nil {
			return out, fmt.Errorf("%s: %w", s.Name, err)
		}
	}
	for _, s := range p.Manifest.Settings {
		project := ""
		if s.PerProject {
			project = tryProject
		}
		if v := env(s.Name); v == "" {
			missing = append(missing, s.Name)
		} else if err := m.Store.SetSetting(p.ID, project, s.Name, v, "check"); err != nil {
			return out, fmt.Errorf("%s: %w", s.Name, err)
		}
	}
	if len(missing) > 0 {
		return out, fmt.Errorf("set these environment variables first: %s", strings.Join(missing, ", "))
	}
	if p.HasMCP() {
		if p, err = m.Check(ctx, p.ID); err != nil {
			return out, err
		}
		for _, t := range p.Tools {
			if !t.IsSkill() {
				out.Tools = append(out.Tools, t.Tool)
			}
		}
	}
	if err := m.Store.Approve(p.ID, p.Digest, nil, Parts{Channel: p.HasChannel(), Trigger: p.HasTrigger()}, "check"); err != nil {
		return out, err
	}
	if err := m.Store.AllowProject(p.ID, tryProject, "check"); err != nil {
		return out, err
	}
	if p.HasTrigger() {
		if out.Tasks, err = m.TryTrigger(ctx, p.ID, tryProject); err != nil {
			return out, fmt.Errorf("[[trigger]]: %w", err)
		}
	}
	if p.HasChannel() {
		if err := m.TryChannel(ctx, p.ID); err != nil {
			return out, fmt.Errorf("[[channel]]: %w", err)
		}
		out.Sent = true
	}
	return out, nil
}

// TryLimit bounds a trial as a whole.
const TryLimit = 3 * time.Minute

// Scaffold writes a small working plugin of one kind (see ScaffoldKinds) into a new or empty folder.
func Scaffold(dir, kind string) error {
	files, ok := scaffolds[kind]
	if !ok {
		return fmt.Errorf("unknown kind %q: want one of %s", kind, strings.Join(ScaffoldKinds, ", "))
	}
	name := filepath.Base(filepath.Clean(dir))
	if abs, err := filepath.Abs(dir); err == nil {
		name = filepath.Base(abs)
	}
	if len(name) < 2 || len(name) > 31 || !nameRe.MatchString(name) {
		return fmt.Errorf("the folder's name becomes the plugin's: %q must be 2 to 31 small letters, digits and single dashes, starting with a letter", name)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // an ordinary source folder
		return err
	}
	if es, err := os.ReadDir(dir); err != nil {
		return err
	} else if len(es) > 0 {
		return fmt.Errorf("%s is not empty", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for n, text := range files {
		n = strings.ReplaceAll(n, "NAME", name)
		if d := filepath.Dir(n); d != "." {
			if err := root.MkdirAll(d, 0o755); err != nil {
				return err
			}
		}
		f, err := root.OpenFile(n, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		_, err = io.WriteString(f, strings.ReplaceAll(text, "NAME", name))
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

// ScaffoldKinds are the kinds baton plugin new can write.
var ScaffoldKinds = []string{"tools", "trigger", "channel", "skill", "routine"}

const scaffoldHead = "name = \"NAME\"\nversion = \"0.1.0\"\ndescription = \"Say in one line what it does\"\n"

var scaffolds = map[string]map[string]string{
	"tools": {
		ManifestFile: scaffoldHead + `
[network]
hosts = [] # the hosts it may reach, such as "api.example.com"

[[mcp]]
command = ["python3", "server.py"]
`,
		"server.py": `"""A complete MCP server without dependencies: one JSON-RPC message a line on stdin and stdout."""
import json
import sys

TOOLS = [{
    "name": "count_words",
    "description": "Counts the words of a text.",
    "inputSchema": {"type": "object", "properties": {"text": {"type": "string"}}, "required": ["text"]},
    "annotations": {"readOnlyHint": True},
}]


def answer(method, params):
    if method == "initialize":
        return {"protocolVersion": params["protocolVersion"], "capabilities": {"tools": {}},
                "serverInfo": {"name": "NAME", "version": "0.1.0"}}
    if method == "tools/list":
        return {"tools": TOOLS}
    if method == "tools/call" and params["name"] == "count_words":
        n = len(params["arguments"]["text"].split())
        return {"content": [{"type": "text", "text": f"{n} words"}]}
    if method == "ping":
        return {}
    raise ValueError("not supported: " + method)


for line in sys.stdin:
    msg = json.loads(line)
    if "id" not in msg:
        continue  # a notification wants no answer
    out = {"jsonrpc": "2.0", "id": msg["id"]}
    try:
        out["result"] = answer(msg["method"], msg.get("params") or {})
    except Exception as e:
        out["error"] = {"code": -32603, "message": str(e)}
    print(json.dumps(out), flush=True)
`,
	},
	"trigger": {
		ManifestFile: scaffoldHead + `
[network]
hosts = [] # the hosts it may reach, such as "api.example.com"

[[trigger]]
command = ["python3", "look.py"]
every = "1h"
`,
		"look.py": `"""Prints one JSON object a line for everything worth a task. Baton files each key once and holds the task."""
import json

for thing in [{"id": 1, "name": "the first thing"}]:
    print(json.dumps({"key": f"thing-{thing['id']}", "title": f"Look at {thing['name']}", "text": "Why it matters."}))
`,
	},
	"channel": {
		ManifestFile: scaffoldHead + `
[network]
hosts = [] # the host that takes the message, such as "api.example.com"

[[channel]]
command = ["python3", "send.py"]
`,
		"send.py": `"""Gets {"id": "...", "text": "..."} on stdin. Exit code 0 means sent; anything else and Baton may try again."""
import json
import sys

message = json.load(sys.stdin)
print("would send:", message["text"], file=sys.stderr)  # send it here
`,
	},
	"skill": {
		ManifestFile: scaffoldHead + `
[[skill]]
path = "skills/NAME"
`,
		"skills/NAME/" + SkillFile: `---
name: NAME
description: Say what the guide is for and when to read it, such as "Use before changing a database schema".
---

# NAME

What an agent should know or do, step by step. Put long details into other files of this folder and name them here.
`,
	},
	"routine": {
		ManifestFile: scaffoldHead + `
[[routine]]
name = "Outdated dependencies"
kind = "report"    # or "plan", with ready_target and max_new
repeat = "weekly"  # or "daily"
weekday = 1        # 0 is Sunday
time = "07:00"
size = "s"
instructions = """
List the direct dependencies that are outdated or have a known security problem, the worst first.
Say for each what an update would change for this project.
"""
`,
	},
}
