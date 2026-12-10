package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestProfile(t *testing.T) {
	tests := []struct {
		name    string
		p       Policy
		want    []string
		notWant []string
	}{
		{
			name: "proxy only",
			p:    Policy{Root: "/r", ProxyPort: 3128, DenyExec: []string{"/opt/hq"}, Mach: []string{"com.apple.trustd.agent"}},
			want: []string{
				`(deny default`,
				`(allow network-outbound (remote ip "localhost:3128"))`,
				`(deny process-exec file-read*` + "\n" + `  (literal "/opt/hq"))`,
				`(global-name "com.apple.trustd.agent")`,
				`(deny file-write-unlink` + "\n" + `  (literal "/r"))`,
				`(local unix-socket (subpath "/r"))`,
				`(remote unix-socket (subpath "/r"))`,
				`(deny system-fcntl (fcntl-command 80 110))`,
				`(subpath "/private/tmp")`,
			},
			notWant: []string{"com.apple.SecurityServer", "com.apple.securityd.xpc", `"localhost:*"`, "network-inbound"},
		},
		{
			name:    "no network",
			p:       Policy{Root: "/r"},
			notWant: []string{"remote ip", "local ip"},
		},
		{
			name: "local network",
			p:    Policy{Root: "/r", ProxyPort: 3128, LocalNetwork: true},
			want: []string{
				`(allow network-bind network-inbound (local ip "localhost:*"))`,
				`(allow network-outbound (remote ip "localhost:*"))`,
			},
		},
		{
			name: "escaping",
			p:    Policy{Root: "/r", Read: []string{`/x/a"b\c`}},
			want: []string{`(subpath "/x/a\"b\\c")`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Profile(tt.p)
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("Profile missing %q in:\n%s", w, got)
				}
			}
			for _, w := range tt.notWant {
				if strings.Contains(got, w) {
					t.Errorf("Profile contains %q in:\n%s", w, got)
				}
			}
		})
	}
}

func TestProfileRuleOrder(t *testing.T) {
	got := Profile(Policy{Root: "/r", Read: []string{"/opt/tool"}, DenyExec: []string{"/opt/tool/bin/real"}})
	order := []string{
		"(allow file-read*)\n",
		"(deny file-read* process-exec",
		`(subpath "/opt/tool")`,
		"(deny process-exec file-read*",
	}
	last := -1
	for _, s := range order {
		i := strings.Index(got, s)
		if i <= last {
			t.Fatalf("Profile: %q at %d, want after %d (later rules win):\n%s", s, i, last, got)
		}
		last = i
	}
}

func fakeFS(links map[string]string, existing ...string) hostFS {
	return hostFS{
		readlink: func(p string) (string, error) {
			if t, ok := links[p]; ok {
				return t, nil
			}
			return "", os.ErrInvalid
		},
		exists:  func(p string) bool { return slices.Contains(existing, p) },
		isDir:   func(p string) bool { return strings.HasSuffix(p, "/") || slices.Contains(existing, p+"/") },
		home:    func() (string, error) { return "/srv/user", nil },
		resolve: func(p string) []string { return []string{p} },
	}
}

// indexSeq returns where seq starts in args, or -1.
func indexSeq(args []string, seq ...string) int {
	for i := range args {
		if i+len(seq) <= len(args) && slices.Equal(args[i:i+len(seq)], seq) {
			return i
		}
	}
	return -1
}

func hasSeq(args []string, seq ...string) bool { return indexSeq(args, seq...) >= 0 }

func TestBwrapArgs(t *testing.T) {
	fs := fakeFS(map[string]string{"/bin": "usr/bin", "/lib": "usr/lib"}, "/sbin", "/opt/hq")
	p := Policy{
		Root:        "/tmp/run",
		Read:        []string{"/opt/tool"},
		Write:       []string{"/srv/cache"},
		DenyExec:    []string{"/opt/hq", "/opt/missing"},
		ProxyPort:   3128,
		ProxySocket: "/tmp/run/proxy.sock",
		Self:        "/usr/local/bin/cah",
	}
	args := bwrapArgs(fs, p, "/tmp/run/work", []string{"HOME=/tmp/run/home", "A=b=c"}, []string{"claude", "-p", "hi"})
	if args[0] != "bwrap" {
		t.Fatalf("args[0] = %q, want bwrap", args[0])
	}
	want := [][]string{
		{"--unshare-net"}, {"--die-with-parent"}, {"--new-session"}, {"--unshare-pid"}, {"--clearenv"}, {"--disable-userns"},
		{"--symlink", "usr/bin", "/bin"},
		{"--symlink", "usr/lib", "/lib"},
		{"--ro-bind", "/sbin", "/sbin"},
		{"--tmpfs", "/home"}, {"--tmpfs", "/root"}, {"--tmpfs", "/tmp"}, {"--tmpfs", "/run"}, {"--tmpfs", "/var/tmp"},
		{"--tmpfs", "/srv/user"},
		{"--ro-bind-try", "/opt/tool", "/opt/tool"},
		{"--bind-try", "/srv/cache", "/srv/cache"},
		{"--bind", "/tmp/run", "/tmp/run"},
		{"--ro-bind", "/dev/null", "/opt/hq"},
		{"--bind", "/tmp/run/proxy.sock", "/tmp/run/proxy.sock"},
		{"--ro-bind", "/usr/local/bin/cah", "/usr/local/bin/cah"},
		{"--chdir", "/tmp/run/work"},
		{"--setenv", "HOME", "/tmp/run/home"},
		{"--setenv", "A", "b=c"},
		{"--", "/usr/local/bin/cah", RelayCommand, "--listen", "127.0.0.1:3128", "--to", "/tmp/run/proxy.sock", "--", "claude", "-p", "hi"},
	}
	for _, w := range want {
		if !hasSeq(args, w...) {
			t.Errorf("BwrapArgs missing %q in %q", w, args)
		}
	}
	for _, bad := range [][]string{{"--ro-bind", "/dev/null", "/opt/missing"}, {"--ro-bind", "/lib64", "/lib64"}} {
		if hasSeq(args, bad...) {
			t.Errorf("BwrapArgs contains %q", bad)
		}
	}
	if !slices.Equal(args[len(args)-3:], []string{"claude", "-p", "hi"}) {
		t.Errorf("BwrapArgs ends with %q, want the agent argv", args[len(args)-3:])
	}
	assertBefore(t, args, []string{"--tmpfs", "/tmp"}, []string{"--bind", "/tmp/run", "/tmp/run"})
	assertBefore(t, args, []string{"--ro-bind-try", "/opt/tool", "/opt/tool"}, []string{"--ro-bind", "/dev/null", "/opt/hq"})
}

func assertBefore(t *testing.T, args, first, second []string) {
	t.Helper()
	if a, b := indexSeq(args, first...), indexSeq(args, second...); a < 0 || b < 0 || a > b {
		t.Errorf("BwrapArgs: %q at %d, want before %q at %d", first, a, second, b)
	}
}

func TestBwrapArgsWithoutProxy(t *testing.T) {
	args := bwrapArgs(fakeFS(nil), Policy{Root: "/r"}, "/r", nil, []string{"true"})
	if !hasSeq(args, "--unshare-net") {
		t.Errorf("BwrapArgs without proxy lacks --unshare-net: %q", args)
	}
	if !hasSeq(args, "--", "true") || slices.Contains(args, RelayCommand) {
		t.Errorf("BwrapArgs without proxy = %q, want the command right after --", args)
	}
}

func TestAvailableUnknownKind(t *testing.T) {
	if err := Available(t.Context(), Kind("jail")); err == nil {
		t.Error("Available(jail) = nil, want an error")
	}
	if err := Available(t.Context(), None); err != nil {
		t.Errorf("Available(None) = %v, want nil", err)
	}
}

func TestLookPath(t *testing.T) {
	if _, err := lookPath("definitely-not-a-tool", []string{"PATH=/usr/bin"}); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("lookPath(missing tool) error = %v, want exec.ErrNotFound", err)
	}
	if got, err := lookPath("/abs/tool", nil); err != nil || got != "/abs/tool" {
		t.Errorf("lookPath(/abs/tool) = %q, %v, want it unchanged", got, err)
	}
}
