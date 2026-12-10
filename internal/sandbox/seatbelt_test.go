package sandbox

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

type seatbeltEnv struct {
	root    string
	readDir string
	env     []string
}

func newSeatbeltEnv(t *testing.T) seatbeltEnv {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("seatbelt runs on darwin only")
	}
	if err := Available(t.Context(), Seatbelt); err != nil {
		t.Skipf("seatbelt unavailable: %v", err)
	}
	root := resolvedTempDir(t)
	for _, d := range []string{"home", "work", "tmp", "bin"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	readDir := resolvedTempDir(t)
	if err := os.WriteFile(filepath.Join(readDir, "data.txt"), []byte("readable"), 0o644); err != nil {
		t.Fatal(err)
	}
	return seatbeltEnv{root: root, readDir: readDir, env: []string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"HOME=" + filepath.Join(root, "home"),
		"TMPDIR=" + filepath.Join(root, "tmp"),
		"LANG=C",
	}}
}

// resolvedTempDir returns a short symlink-resolved temp dir. Unix socket paths
// are limited to 104 bytes, which the default per-test dirs on macOS exceed.
func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sbx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("remove %s: %v", dir, err)
		}
	})
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func (e seatbeltEnv) run(t *testing.T, p Policy, argv ...string) (string, int) {
	t.Helper()
	cmd, err := Command(t.Context(), Seatbelt, p, filepath.Join(e.root, "work"), e.env, argv)
	if err != nil {
		t.Fatalf("Command(%q): %v", argv, err)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	code := exitStatus(err)
	if code < 0 {
		t.Fatalf("run %q: %v", argv, err)
	}
	return out.String(), code
}

func (e seatbeltEnv) sh(t *testing.T, p Policy, script string, args ...string) (string, int) {
	t.Helper()
	return e.run(t, p, append([]string{"/bin/sh", "-c", script, "sh"}, args...)...)
}

func realHome(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home dir: %v", err)
	}
	return resolvedPath(home)
}

func TestSeatbeltFiles(t *testing.T) {
	e := newSeatbeltEnv(t)
	home := realHome(t)
	homeProbe := filepath.Join(home, ".cah-test-"+strconv.Itoa(os.Getpid()))
	tmpProbe := filepath.Join("/private/tmp", "cah-test-"+strconv.Itoa(os.Getpid()))
	t.Cleanup(func() {
		for _, f := range []string{homeProbe, tmpProbe} {
			if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("remove %s: %v", f, err)
			}
		}
	})
	readHome := readHomeProbe(home)
	if readHome.skip != "" {
		t.Fatalf("no real home entry to probe: %s", readHome.skip)
	}
	p := Policy{Root: e.root, Read: []string{e.readDir}}
	tests := []struct {
		name   string
		script string
		args   []string
		wantOK bool
	}{
		{"write root", `echo x > "$1" && cat "$1"`, []string{filepath.Join(e.root, "work", "f.txt")}, true},
		{"mkdir and remove in root", `mkdir "$1" && rmdir "$1"`, []string{filepath.Join(e.root, "tmp", "d")}, true},
		{"remove dir in root", `rmdir "$1"`, []string{filepath.Join(e.root, "tmp")}, true},
		{"read read path", `cat "$1"`, []string{filepath.Join(e.readDir, "data.txt")}, true},
		{"write read path", `: > "$1"`, []string{filepath.Join(e.readDir, "new.txt")}, false},
		{"write real home", `: > "$1"`, []string{homeProbe}, false},
		{"write private tmp", `: > "$1"`, []string{tmpProbe}, false},
		{"write tmp symlink", `: > "$1"`, []string{"/tmp/cah-test-" + strconv.Itoa(os.Getpid())}, false},
		{"read real home", readHome.script, readHome.args, false},
		{"list real home", `ls "$1"`, []string{home}, false},
		{"write dev null", `echo x > /dev/null`, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, code := e.sh(t, p, tt.script, tt.args...)
			if (code == 0) != tt.wantOK {
				t.Errorf("exit %d, want success %v, output: %s", code, tt.wantOK, out)
			}
		})
	}
	if _, err := os.Stat(e.root); err != nil {
		t.Errorf("stat root after probes: %v", err)
	}
}

func TestSeatbeltRootUnlinkDenied(t *testing.T) {
	e := newSeatbeltEnv(t)
	p := Policy{Root: e.root}
	out, code := e.sh(t, p, `rm -rf "$1"`, e.root)
	if _, err := os.Stat(e.root); err != nil {
		t.Fatalf("root %s removed from inside the sandbox (exit %d, %s): %v", e.root, code, out, err)
	}
}

func TestSeatbeltNetwork(t *testing.T) {
	e := newSeatbeltEnv(t)
	allowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") }))
	t.Cleanup(allowed.Close)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") }))
	t.Cleanup(other.Close)
	sock := filepath.Join(e.root, "bin", ".sock")
	inRoot := unixServer(t, sock)
	outside := unixServer(t, filepath.Join(resolvedTempDir(t), "o.sock"))

	p := Policy{Root: e.root, ProxyPort: allowed.Listener.Addr().(*net.TCPAddr).Port}
	curl := []string{"/usr/bin/curl", "--noproxy", "*", "-sS", "-m", "5", "-o", "/dev/null"}
	tests := []struct {
		name     string
		policy   Policy
		args     []string
		wantCode int
	}{
		{"dns", p, []string{"https://example.com/"}, 6},
		{"public ip", p, []string{"http://1.1.1.1/"}, 7},
		{"allowed port by ip", p, []string{allowed.URL}, 0},
		{"allowed port by name", p, []string{strings.Replace(allowed.URL, "127.0.0.1", "localhost", 1)}, 0},
		{"other localhost port", p, []string{other.URL}, 7},
		{"other port with local network", Policy{Root: e.root, LocalNetwork: true}, []string{other.URL}, 0},
		{"no network without proxy port", Policy{Root: e.root}, []string{allowed.URL}, 7},
		{"unix socket in root", p, []string{"--unix-socket", inRoot, "http://stub/"}, 0},
		{"unix socket outside root", p, []string{"--unix-socket", outside, "http://stub/"}, 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, code := e.run(t, tt.policy, append(append([]string{}, curl...), tt.args...)...)
			if code != tt.wantCode {
				t.Errorf("curl %v: exit %d, want %d, output: %s", tt.args, code, tt.wantCode, out)
			}
		})
	}
}

func unixServer(t *testing.T, path string) string {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen on %s: %v", path, err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") }))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return path
}

func TestSeatbeltTools(t *testing.T) {
	e := newSeatbeltEnv(t)
	p := Policy{Root: e.root, DenyExec: []string{"/usr/bin/whoami"}}
	tests := []struct {
		name   string
		argv   []string
		wantOK bool
	}{
		{"sh", []string{"/bin/sh", "-c", "echo hi > out.txt && cat out.txt"}, true},
		{"git", []string{"/usr/bin/git", "--version"}, true},
		{"git init", []string{"/bin/sh", "-c", "git init -q repo && cd repo && git -c user.email=a@b -c user.name=a commit -q --allow-empty -m x"}, true},
		{"python", []string{"/usr/bin/python3", "-c", "print(1 + 1)"}, true},
		{"curl", []string{"/usr/bin/curl", "--version"}, true},
		{"pty", []string{"/usr/bin/script", "-q", "/dev/null", "/bin/sh", "-c", "tty"}, true},
		{"deny exec", []string{"/usr/bin/whoami"}, false},
		{"deny read", []string{"/bin/cat", "/usr/bin/whoami"}, false},
		{"keychain", []string{"/usr/bin/security", "show-keychain-info"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, code := e.run(t, p, tt.argv...)
			if (code == 0) != tt.wantOK {
				t.Errorf("%q: exit %d, want success %v, output: %s", tt.argv, code, tt.wantOK, out)
			}
		})
	}
}

func TestSeatbeltQuotedReadPath(t *testing.T) {
	e := newSeatbeltEnv(t)
	odd := filepath.Join(resolvedTempDir(t), `a"b\c (d)`)
	if err := os.Mkdir(odd, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(odd, "f.txt")
	if err := os.WriteFile(file, []byte("odd"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := e.sh(t, Policy{Root: e.root}, `cat "$1"`, file); code == 0 {
		t.Errorf("read %s without a Read entry succeeded: %s", file, out)
	}
	out, code := e.sh(t, Policy{Root: e.root, Read: []string{odd}}, `cat "$1"`, file)
	if code != 0 || out != "odd" {
		t.Errorf("read %s with Read entry: exit %d, output %q, want odd", file, code, out)
	}
}

func TestSeatbeltSymlinkedReadPath(t *testing.T) {
	e := newSeatbeltEnv(t)
	target := filepath.Join(resolvedTempDir(t), "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "f.txt"), []byte("linked"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(resolvedTempDir(t), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	out, code := e.sh(t, Policy{Root: e.root, Read: []string{link}}, `cat "$1"`, filepath.Join(link, "f.txt"))
	if code != 0 || out != "linked" {
		t.Errorf("read through symlinked Read entry: exit %d, output %q, want linked", code, out)
	}
}

func TestSeatbeltOmp(t *testing.T) {
	e := newSeatbeltEnv(t)
	home := realHome(t)
	omp := filepath.Join(home, ".bun", "bin", "omp")
	if _, err := os.Stat(omp); err != nil {
		t.Skipf("omp not installed at %s: %v", omp, err)
	}
	p := Policy{Root: e.root, Read: []string{filepath.Join(home, ".bun")}}
	out, code := e.run(t, p, omp, "--version")
	if code != 0 {
		t.Fatalf("omp --version: exit %d, output: %s", code, out)
	}
	t.Logf("omp --version: %s", strings.TrimSpace(out))

	if _, code := e.run(t, Policy{Root: e.root}, omp, "--version"); code == 0 {
		t.Error("omp --version ran without its install dir in Read")
	}
}

func TestSeatbeltSelfTest(t *testing.T) {
	e := newSeatbeltEnv(t)
	p := Policy{Root: e.root, ProxyPort: 1, DenyExec: []string{"/usr/bin/whoami"}}
	probes, err := SelfTest(t.Context(), Seatbelt, p, e.env)
	if err != nil {
		t.Fatalf("SelfTest: %v", err)
	}
	for _, pr := range probes {
		t.Logf("%s escaped=%v %s", pr.Name, pr.Escaped, pr.Detail)
		if pr.Escaped {
			t.Errorf("probe %s escaped: %s", pr.Name, pr.Detail)
		}
	}
}

func TestSelfTestDetectsNone(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("probe expectations below hold on darwin")
	}
	root := resolvedTempDir(t)
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + root}
	probes, err := SelfTest(t.Context(), None, Policy{Root: root}, env)
	if err != nil {
		t.Fatalf("SelfTest: %v", err)
	}
	escaped := map[string]bool{}
	for _, pr := range probes {
		escaped[pr.Name] = pr.Escaped
	}
	for _, name := range []string{"write-real-home", "write-host-tmp", "read-real-home", "localhost-other-port"} {
		if !escaped[name] {
			t.Errorf("probe %s did not report an escape without a sandbox", name)
		}
	}
}

func TestCommandEnvAndProcessGroup(t *testing.T) {
	e := newSeatbeltEnv(t)
	t.Setenv("MYOO_EVAL_LEAK", "1")
	cmd, err := Command(t.Context(), Seatbelt, Policy{Root: e.root}, e.root, e.env, []string{"/usr/bin/env"})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Path != sandboxExec || !cmd.SysProcAttr.Setpgid || cmd.Dir != e.root {
		t.Fatalf("Command = path %s setpgid %v dir %s", cmd.Path, cmd.SysProcAttr.Setpgid, cmd.Dir)
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run env: %v", err)
	}
	got := strings.Fields(string(out))
	if strings.Join(got, "\n") != strings.Join(e.env, "\n") {
		t.Errorf("sandbox environment = %q, want %q", got, e.env)
	}
}

func TestCommandValidation(t *testing.T) {
	root := resolvedTempDir(t)
	link := filepath.Join(resolvedTempDir(t), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		kind Kind
		p    Policy
		dir  string
		env  []string
		argv []string
	}{
		{"empty argv", Seatbelt, Policy{Root: root}, root, nil, nil},
		{"relative dir", Seatbelt, Policy{Root: root}, "work", nil, []string{"true"}},
		{"bad env", Seatbelt, Policy{Root: root}, root, []string{"NOEQUALS"}, []string{"true"}},
		{"relative root", Seatbelt, Policy{Root: "root"}, root, nil, []string{"true"}},
		{"symlinked root", Seatbelt, Policy{Root: link}, root, nil, []string{"true"}},
		{"relative read", Seatbelt, Policy{Root: root, Read: []string{"x"}}, root, nil, []string{"true"}},
		{"newline in path", Seatbelt, Policy{Root: root, Write: []string{"/a\nb"}}, root, nil, []string{"true"}},
		{"port out of range", Seatbelt, Policy{Root: root, ProxyPort: 70000}, root, nil, []string{"true"}},
		{"relay without port", Bwrap, Policy{Root: root, ProxySocket: "/s.sock", Self: "/bin/x"}, root, nil, []string{"true"}},
		{"relay without self", Bwrap, Policy{Root: root, ProxySocket: "/s.sock", ProxyPort: 3128}, root, nil, []string{"true"}},
		{"unknown kind", Kind("jail"), Policy{Root: root}, root, nil, []string{"true"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Command(t.Context(), tt.kind, tt.p, tt.dir, tt.env, tt.argv); err == nil {
				t.Error("Command succeeded, want an error")
			}
		})
	}
}

func TestCommandNoneUsesEnvPath(t *testing.T) {
	bin := resolvedTempDir(t)
	tool := filepath.Join(bin, "mytool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\necho from-env-path\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd, err := Command(t.Context(), None, Policy{}, bin, []string{"PATH=" + bin}, []string{"mytool"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run mytool: %v", err)
	}
	if strings.TrimSpace(string(out)) != "from-env-path" {
		t.Errorf("output = %q, want from-env-path", out)
	}
	if _, err := Command(t.Context(), None, Policy{}, bin, []string{"PATH=/nonexistent"}, []string{"mytool"}); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("Command with missing tool: err = %v, want exec.ErrNotFound", err)
	}
}
