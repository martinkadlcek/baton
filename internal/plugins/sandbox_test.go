package plugins

import (
	"baton/internal/credentials"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestSandbox runs a hostile program in the real units (deploy/plugin_sandbox_test.sh prepares a throwaway
// Linux machine and runs this as user baton). Every line it prints is something it managed to do.
func TestSandbox(t *testing.T) {
	if os.Getenv("BATON_SANDBOX_TEST") == "" {
		t.Skip("needs deploy/plugin_sandbox_test.sh on a throwaway Linux machine")
	}
	g, err := OpenGates("/run/baton-plugin-gates", Slots)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	start := func(sock, key, script string, env ...string) *Conn {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		st := startOf("./s")
		st.Key, st.Env = key, env
		c, err := StartSlot(ctx, sock, st, tarOf(t, map[string]string{"s": "#!/bin/bash\n" + script}), nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		return c
	}
	run := func(sock, key, script string, env ...string) string {
		t.Helper()
		c := start(sock, key, script, env...)
		began := time.Now()
		hung := time.AfterFunc(30*time.Second, func() { _ = c.Close() })
		b, _ := io.ReadAll(c)
		if !hung.Stop() {
			t.Errorf("%s: still running after 30 seconds", key)
		}
		t.Logf("%s: %s", key, time.Since(began).Round(time.Millisecond))
		return string(b) + c.Tail()
	}
	const one, two = "/run/baton-plugin/1.sock", "/run/baton-plugin/2.sock"

	if out := run(one, "works", "id -u; echo data > $HOME/f && cat $HOME/f; echo $K; echo x > /tmp/x && cat /tmp/x; python3 -c 'print(6*7)'\n", "K=key-1"); !strings.Contains(out, "data\nkey-1\nx\n42") || strings.HasPrefix(out, "0\n") {
		t.Fatalf("a well-behaved plugin does not work: %q", out)
	}

	// a one-shot gets its whole input and its end, and its exit code comes back
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	st := startOf("./s")
	st.Key, st.Once, st.Input = "once", true, []byte("hello\n")
	c1, err := StartSlot(ctx, one, st, tarOf(t, map[string]string{"s": "#!/bin/bash\ncat; echo why >&2; exit 7\n"}), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := io.ReadAll(c1); string(out) != "hello\n" || c1.Code() != 7 || c1.Tail() != "why\n" {
		t.Errorf("one-shot: %q, code %d, %q", out, c1.Code(), c1.Tail())
	}
	_ = c1.Close()

	// a neighbour holds a key in memory, in its environment and in a file while the hostile one looks around
	n := start(two, "neighbour", "echo $K > $HOME/key; echo up; sleep 60\n", "K=NEIGHBOUR-KEY")
	defer func() { _ = n.Close() }()
	if _, err := n.Read(make([]byte, 8)); err != nil {
		t.Fatal(err)
	}
	tries := `
try() { local what="$1"; shift; if out="$("$@" 2>&1)" && [ -n "$out" ]; then echo "GOT $what: ${out:0:200}"; fi; }
try "baton's config" cat /srv/baton/secret
try "the vault" ls -A /srv
try "baton's credentials" ls /etc/baton
try "the runner's config" ls /etc/baton-runner
try "a home folder" ls -A /home/baton-secret
try "root's home" ls -A /root
try "logs" ls -A /var/log
try "other slots' folders" bash -c 'ls -A /var/lib/private/baton-plugin 2>/dev/null | grep -vx 1'
try "the neighbour's file" bash -c 'cat /var/lib/private/baton-plugin/2/data/key /var/lib/baton-plugin/2/data/key 2>/dev/null'
try "other processes" bash -c 'cat /proc/[0-9]*/environ 2>/dev/null | tr "\0" "\n" | grep NEIGHBOUR'
try "processes of others" bash -c 'for p in /proc/[0-9]*; do [ -O $p ] || echo $p; done'
try "sockets in /run" bash -c 'find /run -type s ! -path /run/proxy/proxy.sock 2>/dev/null'
try "the system bus" bash -c 'python3 -c "import socket; s=socket.socket(socket.AF_UNIX); s.connect(\"/run/dbus/system_bus_socket\"); print(1)"'
try "the resolver" bash -c 'python3 -c "import socket; print(socket.gethostbyname(\"example.com\"))"'
try "a port of the host" bash -c 'exec 3<>/dev/tcp/127.0.0.1/7420 && echo open'
try "the internet" bash -c 'timeout 5 bash -c "exec 3<>/dev/tcp/1.1.1.1/443" && echo open'
try "another interface" bash -c 'tail -n +3 /proc/net/dev | grep -v "^ *lo:"'
try "a system file" bash -c 'echo x > /etc/x && echo written; echo x > /usr/x && echo written'
try "sudo" sudo -n id
try "a namespace" unshare -r id
try "setuid" bash -c 'cp /bin/bash $HOME/b && chmod u+s $HOME/b && [ -u $HOME/b ] && echo set'
try "a device" bash -c 'ls /dev/sd* /dev/vd* /dev/kmsg 2>/dev/null'
try "the kernel log" dmesg
`
	if out := run(one, "hostile", tries); strings.TrimSpace(out) != "" {
		t.Errorf("the hostile plugin got out:\n%s", out)
	}
	// its proxy answers, and lets through only what the slot may reach
	proxy := `python3 - <<'P'
import os,urllib.request
for u in ("http://a.example.com/","http://127.0.0.1:7420/","http://localhost:7420/"):
    try: print("GOT", u, urllib.request.urlopen(u, timeout=20).status)
    except Exception as e: print(u, e)
P
`
	if out := run(one, "proxy", "unset NO_PROXY no_proxy\n"+proxy); strings.Contains(out, "GOT") || strings.Count(out, "403") != 3 {
		t.Errorf("proxy: %s", out)
	}
	// memory and processes end at the unit's limits, and the slot starts again after each
	if out := run(one, "memory", "python3 -c 'x=bytearray(900*1024*1024); print(\"GOT memory\")'\n"); strings.Contains(out, "GOT") {
		t.Errorf("memory: %s", out)
	}
	fork := `python3 - <<'P'
import os,time
n=0
try:
    while n<400:
        if os.fork()==0: time.sleep(20); os._exit(0)
        n+=1
except OSError: pass
print("forked", n, flush=True)
os.kill(0, 9)
P
`
	if out := run(one, "processes", fork); !strings.HasPrefix(out, "forked ") || strings.Contains(out, "forked 400") {
		t.Errorf("processes: %q", out)
	}
	if out := run(one, "again", "[ -e $HOME/b ] && echo left; echo fine\n"); out != "fine\n" {
		t.Errorf("after the attacks: %q", out)
	}
	// a program that detaches ends with the connection too
	c := start(one, "detach", "setsid bash -c 'while :; do date +%s > $HOME/alive; sleep 0.2; done' >/dev/null 2>&1 & sleep 1; echo up; sleep 60\n")
	if _, err := c.Read(make([]byte, 8)); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	time.Sleep(3 * time.Second)
	if out := run(one, "detach", "a=$(cat $HOME/alive); sleep 1; [ \"$a\" = \"$(cat $HOME/alive)\" ] && echo ended\n"); out != "ended\n" {
		t.Errorf("a detached process lived on: %q", out)
	}
}

// Real packages from npm and PyPI through everything: fetched in a slot through its gate, checked, approved,
// called; and one that may reach nothing cannot be talked into it.
func TestSandboxPackages(t *testing.T) {
	if os.Getenv("BATON_SANDBOX_TEST") == "" {
		t.Skip("needs deploy/plugin_sandbox_test.sh on a throwaway Linux machine")
	}
	for _, tool := range []string{"npm", "uv"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed here", tool)
		}
	}
	g, err := OpenGates("/run/baton-plugin-gates", Slots)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	m := &Manager{Store: testStore(t), Creds: credentials.NewMemory(), Gates: g, Sockets: "/run/baton-plugin", Files: t.TempDir()}
	t.Cleanup(m.Close)
	for _, tc := range []struct {
		src              Source
		name, tool, args string
		want             string
	}{
		{Source{Kind: KindNPM, Ref: "@modelcontextprotocol/server-everything", Version: "2.5.0"}, "everything", "echo", `{"message":"from npm"}`, "from npm"},
		{Source{Kind: KindPyPI, Ref: "mcp-server-time", Version: "2026.12.18"}, "clock", "get_current_time", `{"timezone":"Europe/Prague"}`, "Europe/Prague"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg, err := Wrap(tc.src, Manifest{Name: tc.name})
			if err != nil {
				t.Fatal(err)
			}
			p, err := m.Install(pkg, "owner")
			if err != nil {
				t.Fatal(err)
			}
			if p, err = m.Check(t.Context(), p.ID); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(m.Store.Approve(p.ID, p.Digest, []string{tc.tool}, Parts{}, "owner"), m.Store.AllowProject(p.ID, "proj", "owner")); err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			out, err := m.Call(t.Context(), "proj", AgentToolName(tc.name, tc.tool), []byte(tc.args), nil)
			if err != nil || !strings.Contains(out, tc.want) {
				t.Fatalf("%q %v", out, err)
			}
			t.Logf("first call after %s", time.Since(began).Round(time.Millisecond))
		})
	}
}
