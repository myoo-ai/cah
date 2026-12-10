// Package sandbox confines an agent process with the OS sandbox of the host:
// Seatbelt (sandbox-exec) on macOS and bubblewrap on Linux.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Kind names a sandbox backend.
type Kind string

const (
	Seatbelt Kind = "seatbelt"
	Bwrap    Kind = "bwrap"
	// None runs the agent without OS isolation. The caller must opt in explicitly.
	None Kind = "none"
)

const sandboxExec = "/usr/bin/sandbox-exec"

// Policy describes what a sandboxed process may touch. All paths are absolute.
type Policy struct {
	// Root is the run root. The agent may read and write it. It must be symlink-resolved.
	Root string
	// Read lists extra readable host paths such as harness install dirs and toolchains.
	Read []string
	// Write lists extra writable host paths.
	Write []string
	// DenyExec lists host binaries the agent may neither run nor read.
	DenyExec []string
	// Hide lists host paths the agent may not read even inside readable trees such as /etc, for example the
	// hub's own configuration.
	Hide []string
	// ProxyPort is the loopback port the agent may connect to. On macOS that is
	// the host proxy, on Linux the relay inside the network namespace. Zero
	// means no network at all.
	ProxyPort int
	// ProxySocket is the Unix socket of the host proxy that the Linux relay forwards to.
	ProxySocket string
	// LocalNetwork allows binding and connecting any localhost port. It is off by
	// default because host services listening on localhost become reachable.
	LocalNetwork bool
	// Mach lists extra macOS mach services, e.g. com.apple.trustd.agent.
	Mach []string
	// Self is the absolute path of the running cah binary, used by the Linux relay.
	Self string
}

// Default returns the native backend of this OS, or None when there is none.
func Default() Kind {
	switch runtime.GOOS {
	case "darwin":
		return Seatbelt
	case "linux":
		return Bwrap
	}
	return None
}

// Available reports whether backend k works on this host.
func Available(ctx context.Context, k Kind) error {
	switch k {
	case None:
		return nil
	case Seatbelt:
		return seatbeltAvailable(ctx)
	case Bwrap:
		return bwrapAvailable(ctx)
	}
	return fmt.Errorf("unknown sandbox kind %q", k)
}

func seatbeltAvailable(ctx context.Context) error {
	if _, err := os.Stat(sandboxExec); err != nil {
		return fmt.Errorf("seatbelt sandbox: %w", err)
	}
	out, err := exec.CommandContext(ctx, sandboxExec, "-p", "(version 1)(allow default)", "/usr/bin/true").CombinedOutput()
	if err != nil {
		return fmt.Errorf("run %s with a trivial profile: %w: %s", sandboxExec, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func bwrapAvailable(ctx context.Context) error {
	path, err := exec.LookPath("bwrap")
	if err != nil {
		return fmt.Errorf("find bwrap on PATH (install the bubblewrap package): %w", err)
	}
	out, err := exec.CommandContext(ctx, path, "--ro-bind", "/", "/", "--unshare-all", "true").CombinedOutput()
	if err != nil {
		return fmt.Errorf("run %s --ro-bind / / --unshare-all true: %w: %s (if user namespaces are restricted, run "+
			"sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0 or install an AppArmor profile for bwrap)",
			path, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Command builds the command that runs argv in dir under backend k with policy p.
// The command environment is exactly env. The process starts in a new process
// group, and cancelling ctx kills that group. The caller sets stdio and runs it.
func Command(ctx context.Context, k Kind, p Policy, dir string, env []string, argv []string) (*exec.Cmd, error) {
	if err := validate(k, p, dir, env, argv); err != nil {
		return nil, err
	}
	var cmd *exec.Cmd
	switch k {
	case Seatbelt:
		args := append([]string{"-p", Profile(p), "--"}, argv...)
		cmd = exec.CommandContext(ctx, sandboxExec, args...)
	case Bwrap:
		path, err := exec.LookPath("bwrap")
		if err != nil {
			return nil, fmt.Errorf("find bwrap on PATH: %w", err)
		}
		cmd = exec.CommandContext(ctx, path, BwrapArgs(p, dir, env, argv)[1:]...)
	case None:
		path, err := lookPath(argv[0], env)
		if err != nil {
			return nil, err
		}
		cmd = exec.CommandContext(ctx, path, argv[1:]...)
	default:
		return nil, fmt.Errorf("unknown sandbox kind %q", k)
	}
	cmd.Dir = dir
	cmd.Env = append([]string{}, env...)
	setProcessGroup(cmd)
	return cmd, nil
}

func validate(k Kind, p Policy, dir string, env []string, argv []string) error {
	if len(argv) == 0 {
		return errors.New("sandbox command: empty argv")
	}
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("sandbox command dir %q is not absolute", dir)
	}
	for _, kv := range env {
		if !strings.Contains(kv, "=") || strings.HasPrefix(kv, "=") {
			return fmt.Errorf("sandbox env entry %q is not KEY=VALUE", kv)
		}
	}
	if k == None {
		return nil
	}
	if err := checkRoot(p.Root); err != nil {
		return err
	}
	if p.ProxyPort < 0 || p.ProxyPort > 65535 {
		return fmt.Errorf("sandbox proxy port %d out of range", p.ProxyPort)
	}
	paths := map[string][]string{"read": p.Read, "write": p.Write, "deny-exec": p.DenyExec, "hide": p.Hide}
	for kind, list := range paths {
		for _, path := range list {
			if err := checkPath(path); err != nil {
				return fmt.Errorf("sandbox %s path: %w", kind, err)
			}
		}
	}
	if k == Bwrap && p.ProxySocket != "" {
		if p.ProxyPort == 0 {
			return fmt.Errorf("sandbox proxy socket %s needs a proxy port for the relay", p.ProxySocket)
		}
		if err := checkPath(p.Self); err != nil {
			return fmt.Errorf("sandbox relay binary: %w", err)
		}
		if err := checkPath(p.ProxySocket); err != nil {
			return fmt.Errorf("sandbox proxy socket: %w", err)
		}
	}
	return nil
}

func checkRoot(root string) error {
	if err := checkPath(root); err != nil {
		return fmt.Errorf("sandbox root: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolve sandbox root %s: %w", root, err)
	}
	if resolved != root {
		return fmt.Errorf("sandbox root %s is not symlink-resolved (resolves to %s)", root, resolved)
	}
	return nil
}

func checkPath(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("path %q is not absolute and clean", path)
	}
	if strings.ContainsFunc(path, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("path %q contains a control character", path)
	}
	return nil
}

// lookPath resolves name against the PATH in env rather than the host PATH.
func lookPath(name string, env []string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	pathVar := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathVar = v
		}
	}
	for _, dir := range filepath.SplitList(pathVar) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("find %s on sandbox PATH %q: %w", name, pathVar, exec.ErrNotFound)
}

// resolvedVariants returns path and, when it differs, its symlink-resolved form.
// A path that does not resolve is returned unchanged, so rules still name it.
func resolvedVariants(path string) []string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved == path {
		return []string{path}
	}
	return []string{path, resolved}
}
