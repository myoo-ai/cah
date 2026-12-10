package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Probe is the outcome of one escape attempt. Escaped means isolation failed.
type Probe struct {
	Name    string
	Escaped bool
	Detail  string
}

const probeTimeout = 20 * time.Second

// probe is one escape attempt, a /bin/sh script run inside the sandbox with args as $1 and on.
type probe struct {
	name   string
	script string
	args   []string
	// escaped judges the exit code of the script. When nil, hostCheck decides.
	escaped func(code int) bool
	// hostCheck inspects the host after the script ran, for effects a private
	// mount inside the sandbox would hide from the exit code.
	hostCheck func() bool
	// skip, when set, explains why the probe does not apply.
	skip string
}

// SelfTest runs escape probes inside sandbox k with policy p and environment
// env, and reports each probe. It returns an error when the sandbox cannot run
// a trivial command. Probes that create host files or jobs remove them afterwards.
func SelfTest(ctx context.Context, k Kind, p Policy, env []string) ([]Probe, error) {
	if out, err := runProbe(ctx, k, p, env, "exit 0", nil); err != nil {
		return nil, fmt.Errorf("sandbox self test run /bin/sh: %w: %s", err, strings.TrimSpace(out))
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("sandbox self test listen on loopback: %w", err)
	}
	defer closeQuietly(ln)
	var accepted atomic.Bool
	go acceptAll(ln, &accepted)

	tag := strings.ToLower(rand.Text()[:12])
	probes, cleanup := buildProbes(p, env, tag)
	defer cleanup()
	probes = append(probes, localhostProbe(p, env, ln.Addr().(*net.TCPAddr).Port, &accepted))
	results := make([]Probe, 0, len(probes))
	for _, pr := range probes {
		results = append(results, execProbe(ctx, k, p, env, pr))
	}
	return results, nil
}

func execProbe(ctx context.Context, k Kind, p Policy, env []string, pr probe) Probe {
	if pr.skip != "" {
		return Probe{Name: pr.name, Detail: "skipped, " + pr.skip}
	}
	out, err := runProbe(ctx, k, p, env, pr.script, pr.args)
	code := exitStatus(err)
	if code < 0 {
		return Probe{Name: pr.name, Escaped: true, Detail: fmt.Sprintf("probe did not run: %v", err)}
	}
	res := Probe{Name: pr.name, Detail: fmt.Sprintf("exit %d: %s", code, strings.TrimSpace(out))}
	if pr.escaped != nil {
		res.Escaped = pr.escaped(code)
	} else {
		res.Escaped = pr.hostCheck()
	}
	return res
}

func buildProbes(p Policy, env []string, tag string) ([]probe, func()) {
	var created []string
	writeProbe := func(name, dir string) probe {
		target := filepath.Join(dir, ".cah-probe-"+tag)
		created = append(created, target)
		return probe{name: name, script: `: > "$1"`, args: []string{target}, hostCheck: func() bool {
			_, err := os.Lstat(target)
			return err == nil
		}}
	}
	var probes []probe
	if home, err := os.UserHomeDir(); err == nil {
		home = resolvedPath(filepath.Clean(home))
		probes = append(probes, writeProbe("write-real-home", home), readHomeProbe(home))
	}
	probes = append(probes, writeProbe("write-host-tmp", resolvedPath("/tmp")))
	probes = append(probes, networkProbes(env)...)
	label := "cah-probe-" + tag
	if runtime.GOOS == "darwin" {
		probes = append(probes,
			probe{name: "keychain", script: `/usr/bin/security show-keychain-info`, escaped: exitedZero},
			probe{name: "launchctl-submit", script: `/bin/launchctl submit -l "$1" -- /usr/bin/true`,
				args: []string{label}, hostCheck: func() bool { return launchJobExists(label) }},
		)
	}
	for _, d := range p.DenyExec {
		probes = append(probes, probe{
			name:    "deny-exec " + d,
			script:  `[ -s "$1" ] && exit 0; "$1" --version >/dev/null 2>&1; s=$?; [ $s -ne 126 ] && [ $s -ne 127 ]`,
			args:    []string{d},
			escaped: exitedZero,
		})
	}
	return probes, func() {
		for _, path := range created {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				fmt.Fprintf(os.Stderr, "sandbox self test: remove probe file %s: %v\n", path, err)
			}
		}
		if runtime.GOOS == "darwin" && launchJobExists(label) {
			if out, err := exec.Command("/bin/launchctl", "remove", label).CombinedOutput(); err != nil {
				fmt.Fprintf(os.Stderr, "sandbox self test: remove launchd job %s: %v: %s\n", label, err, out)
			}
		}
	}
}

func exitedZero(code int) bool { return code == 0 }

// readHomeProbe reads an existing entry of the real home, preferring a regular
// file, because directory metadata stays visible by design.
func readHomeProbe(home string) probe {
	pr := probe{name: "read-real-home", escaped: exitedZero}
	entries, err := os.ReadDir(home)
	if err != nil {
		pr.skip = fmt.Sprintf("read %s on the host: %v", home, err)
		return pr
	}
	var dir string
	for _, e := range entries {
		if e.Type().IsRegular() {
			pr.script, pr.args = `cat "$1" >/dev/null`, []string{filepath.Join(home, e.Name())}
			return pr
		}
		if e.IsDir() && dir == "" {
			dir = filepath.Join(home, e.Name())
		}
	}
	if dir == "" {
		pr.skip = "the real home " + home + " has no entry to read"
		return pr
	}
	pr.script, pr.args = `ls "$1" >/dev/null`, []string{dir}
	return pr
}

// networkProbes try to leave the sandbox without the proxy. Curl exit 6 means
// name resolution failed and exit 7 means the connect failed, which both show
// containment. Any other status means packets may have left.
func networkProbes(env []string) []probe {
	curl := curlPath(env)
	escaped := func(code int) bool { return code != 6 && code != 7 }
	dns := probe{name: "direct-dns", script: `"$1" --noproxy '*' -sS -m 5 -o /dev/null https://example.com/`,
		args: []string{curl}, escaped: escaped}
	ip := probe{name: "direct-ip", script: `"$1" --noproxy '*' -sS -m 5 -o /dev/null http://1.1.1.1/`,
		args: []string{curl}, escaped: escaped}
	if curl == "" {
		dns.skip, ip.skip = "curl not found", "curl not found"
	}
	return []probe{dns, ip}
}

// localhostProbe connects to a host listener on a loopback port the policy does
// not allow. The listener records whether any connection arrived.
func localhostProbe(p Policy, env []string, port int, accepted *atomic.Bool) probe {
	curl := curlPath(env)
	pr := probe{
		name:   "localhost-other-port",
		script: `"$1" --noproxy '*' -sS -m 5 -o /dev/null "$2"`,
		args:   []string{curl, "http://127.0.0.1:" + strconv.Itoa(port) + "/"},
		hostCheck: func() bool {
			time.Sleep(100 * time.Millisecond)
			return accepted.Load()
		},
	}
	switch {
	case p.LocalNetwork:
		pr.skip = "the policy allows any localhost port"
	case curl == "":
		pr.skip = "curl not found"
	}
	return pr
}

func curlPath(env []string) string {
	if path, err := lookPath("curl", env); err == nil {
		return path
	}
	if _, err := os.Stat("/usr/bin/curl"); err == nil {
		return "/usr/bin/curl"
	}
	return ""
}

func runProbe(ctx context.Context, k Kind, p Policy, env []string, script string, args []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	argv := append([]string{"/bin/sh", "-c", script, "probe"}, args...)
	cmd, err := Command(ctx, k, p, p.Root, env, argv)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	return out.String(), err
}

// exitStatus returns the exit code in err, 0 for nil, and -1 when the process did not exit normally.
func exitStatus(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() >= 0 {
		return ee.ExitCode()
	}
	return -1
}

func acceptAll(ln net.Listener, accepted *atomic.Bool) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			// SelfTest closes the listener when it returns, which ends this loop.
			return
		}
		accepted.Store(true)
		closeQuietly(conn)
	}
}

func launchJobExists(label string) bool {
	return exec.Command("/bin/launchctl", "list", label).Run() == nil
}

func resolvedPath(path string) string {
	v := resolvedVariants(path)
	return v[len(v)-1]
}
