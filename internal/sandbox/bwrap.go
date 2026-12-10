package sandbox

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// usrMergeDirs are the top-level dirs that are symlinks into /usr on merged-usr systems.
var usrMergeDirs = []string{"/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32"}

var bwrapTmpfs = []string{"/tmp", "/run", "/home", "/root", "/var/tmp"}

// hostFS is the view of the host file system that BwrapArgs needs. Tests replace it.
type hostFS struct {
	readlink func(string) (string, error)
	exists   func(string) bool
	isDir    func(string) bool
	home     func() (string, error)
	resolve  func(string) []string
}

var realFS = hostFS{
	readlink: os.Readlink,
	exists: func(path string) bool {
		_, err := os.Lstat(path)
		return err == nil
	},
	isDir: func(path string) bool {
		st, err := os.Stat(path)
		return err == nil && st.IsDir()
	},
	home:    os.UserHomeDir,
	resolve: resolvedVariants,
}

// BwrapArgs returns the full bwrap argv, starting with "bwrap", that runs argv
// in dir with exactly env under policy p. Host paths keep their location inside
// the sandbox. With p.ProxySocket set, argv runs below the relay of p.Self.
func BwrapArgs(p Policy, dir string, env []string, argv []string) []string {
	return bwrapArgs(realFS, p, dir, env, argv)
}

func bwrapArgs(fs hostFS, p Policy, dir string, env []string, argv []string) []string {
	a := []string{
		"bwrap",
		"--unshare-user", "--unshare-pid", "--unshare-ipc", "--unshare-uts", "--unshare-cgroup-try", "--unshare-net",
		"--disable-userns", "--die-with-parent", "--new-session", "--clearenv",
		"--ro-bind", "/usr", "/usr",
	}
	for _, d := range usrMergeDirs {
		if target, err := fs.readlink(d); err == nil {
			a = append(a, "--symlink", target, d)
			continue
		}
		if fs.exists(d) {
			a = append(a, "--ro-bind", d, d)
		}
	}
	a = append(a, "--ro-bind", "/etc", "/etc", "--proc", "/proc", "--dev", "/dev")
	tmpfs := append([]string{}, bwrapTmpfs...)
	if home, err := fs.home(); err == nil {
		tmpfs = append(tmpfs, fs.resolve(filepath.Clean(home))...)
	}
	for _, t := range tmpfs {
		a = append(a, "--tmpfs", t)
	}
	// hidden paths come before the binds, so the root and the readable paths below a hidden directory stay visible
	for _, h := range p.Hide {
		for _, v := range fs.resolve(h) {
			switch {
			case fs.isDir(v):
				a = append(a, "--tmpfs", v)
			case fs.exists(v):
				a = append(a, "--ro-bind", "/dev/null", v)
			}
		}
	}
	for _, r := range p.Read {
		for _, v := range fs.resolve(r) {
			a = append(a, "--ro-bind-try", v, v)
		}
	}
	for _, w := range p.Write {
		for _, v := range fs.resolve(w) {
			a = append(a, "--bind-try", v, v)
		}
	}
	a = append(a, "--bind", p.Root, p.Root)
	for _, d := range p.DenyExec {
		for _, v := range fs.resolve(d) {
			if fs.exists(v) {
				a = append(a, "--ro-bind", "/dev/null", v)
			}
		}
	}
	if p.ProxySocket != "" {
		a = append(a, "--bind", p.ProxySocket, p.ProxySocket, "--ro-bind", p.Self, p.Self)
	}
	a = append(a, "--chdir", dir)
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			a = append(a, "--setenv", k, v)
		}
	}
	a = append(a, "--")
	if p.ProxySocket != "" {
		listen := "127.0.0.1:" + strconv.Itoa(p.ProxyPort)
		a = append(a, p.Self, RelayCommand, "--listen", listen, "--to", p.ProxySocket, "--")
	}
	return append(a, argv...)
}
