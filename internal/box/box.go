// Package box builds the isolated environment of one agent run and removes it afterwards.
//
// A box is a directory with the directories of Dirs. The agent's commands run inside it under
// the OS sandbox (bubblewrap on Linux, Seatbelt on macOS) and reach the network only through the hub's proxy, which
// allows the hosts of the agent's configuration and logs every attempt. Files are read and written through
// os.Root, so paths can't leave the box.
package box

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/myoo-ai/cah/internal/netproxy"
	"github.com/myoo-ai/cah/internal/sandbox"
)

// relayPort is the port the Linux relay listens on inside the network namespace.
const relayPort = 3128

var systemPath = []string{"/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin", "/opt/homebrew/bin"}

// Dirs are the directories of a box.
var Dirs = []string{"workspace", "outputs", "memory", "home", "tmp", "bin"}

// File is a host file copied into the box.
type File struct {
	From string
	To   string
	Mode fs.FileMode
}

// Options describe a box.
type Options struct {
	// Parent is the directory that holds the boxes.
	Parent string
	ID     string
	Kind   sandbox.Kind
	// Self is the cah binary, which relays the network inside the Linux sandbox and connects ssh to the proxy.
	Self string
	// Workspace is a directory copied into workspace/. Empty leaves it empty.
	Workspace string
	// Memory is the agent's memory directory, copied into memory/ if it exists.
	Memory  string
	Files   []File
	Network []string
	// Hide lists host paths the commands may not read.
	Hide []string
}

// Box is a prepared environment.
type Box struct {
	Root   string
	kind   sandbox.Kind
	policy sandbox.Policy
	proxy  *netproxy.Proxy
	env    []string
	root   *os.Root
}

// Open prepares a box. Close stops its proxy and Remove deletes it.
func Open(o Options) (b *Box, err error) {
	parent, err := filepath.EvalSymlinks(o.Parent)
	if err != nil {
		return nil, err
	}
	b = &Box{Root: filepath.Join(parent, o.ID), kind: o.Kind}
	if err := os.Mkdir(b.Root, 0o700); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, b.Close(), b.Remove())
		}
	}()
	for _, d := range Dirs {
		if err := os.Mkdir(b.Path(d), 0o700); err != nil {
			return nil, err
		}
	}
	if b.root, err = os.OpenRoot(b.Root); err != nil {
		return nil, err
	}
	if o.Workspace != "" {
		if err := copyTree(b.Path("workspace"), os.DirFS(o.Workspace), 0); err != nil {
			return nil, fmt.Errorf("copy workspace: %w", err)
		}
	}
	if st, err := os.Stat(o.Memory); err == nil && st.IsDir() {
		if err := copyTree(b.Path("memory"), os.DirFS(o.Memory), 0); err != nil {
			return nil, fmt.Errorf("copy memory: %w", err)
		}
	}
	for _, f := range o.Files {
		if err := b.copyFile(f); err != nil {
			return nil, err
		}
	}
	b.policy = sandbox.Policy{Root: b.Root, Hide: o.Hide, Self: o.Self}
	if o.Self != "" {
		b.policy.Read = []string{o.Self}
	}
	proxyURL := ""
	if len(o.Network) > 0 {
		if proxyURL, err = b.startProxy(o.Network); err != nil {
			return nil, err
		}
		if err := b.writeSSH(o.Self); err != nil {
			return nil, err
		}
	}
	b.env = b.environment(proxyURL)
	return b, nil
}

// Path is the host path of a path inside the box.
func (b *Box) Path(rel string) string { return filepath.Join(b.Root, rel) }

func (b *Box) copyFile(f File) error {
	data, err := os.ReadFile(f.From)
	if err != nil {
		return fmt.Errorf("copy %s: %w", f.From, err)
	}
	mode := f.Mode
	if mode == 0 {
		mode = 0o600
	}
	if err := b.root.MkdirAll(filepath.Dir(f.To), 0o700); err != nil {
		return err
	}
	return b.root.WriteFile(f.To, data, mode)
}

func (b *Box) startProxy(allow []string) (string, error) {
	sock := ""
	if b.kind == sandbox.Bwrap {
		sock = b.Path("proxy.sock")
	}
	px, err := netproxy.Start(netproxy.Policy{Allow: allow}, sock)
	if err != nil {
		return "", fmt.Errorf("start proxy: %w", err)
	}
	b.proxy = px
	if b.kind != sandbox.Bwrap {
		b.policy.ProxyPort = px.Port()
		return px.URL(), nil
	}
	b.policy.ProxyPort, b.policy.ProxySocket = relayPort, sock
	u, err := url.Parse(px.URL())
	if err != nil {
		return "", err
	}
	u.Host = "127.0.0.1:" + strconv.Itoa(relayPort)
	return u.String(), nil
}

// writeSSH sends ssh through the proxy. ssh finds ~/.ssh through the user database, which names a home outside the
// box, so wrappers in bin/ pass the box's configuration explicitly.
func (b *Box) writeSSH(self string) error {
	if _, err := os.Stat("/usr/bin/ssh"); err != nil || self == "" {
		return nil
	}
	dir := b.Path("home/.ssh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// a known_hosts file copied into the box pins the hosts' keys, without one each box trusts what it sees first
	known := filepath.Join(dir, "known_hosts")
	check := "accept-new"
	if _, err := os.Stat(known); err == nil {
		check = "yes"
	}
	var conf strings.Builder
	fmt.Fprintf(&conf, "Host *\n  ProxyCommand %q __connect %%h %%p\n  UserKnownHostsFile %q\n  StrictHostKeyChecking %s\n  BatchMode yes\n", self, known, check)
	keys, _ := filepath.Glob(filepath.Join(dir, "id_*"))
	for _, k := range keys {
		if !strings.HasSuffix(k, ".pub") {
			fmt.Fprintf(&conf, "  IdentityFile %q\n", k)
		}
	}
	confPath := filepath.Join(dir, "config")
	if err := os.WriteFile(confPath, []byte(conf.String()), 0o600); err != nil {
		return err
	}
	for _, tool := range []string{"ssh", "scp", "sftp"} {
		script := fmt.Sprintf("#!/bin/sh\nexec /usr/bin/%s -F %q \"$@\"\n", tool, confPath)
		if err := os.WriteFile(b.Path("bin/"+tool), []byte(script), 0o755); err != nil {
			return err
		}
	}
	return nil
}

func (b *Box) environment(proxyURL string) []string {
	path := []string{b.Path("bin")}
	for _, d := range systemPath {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			path = append(path, d)
		}
	}
	name := "agent"
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	lang := "C.UTF-8"
	if runtime.GOOS == "darwin" {
		lang = "en_US.UTF-8"
	}
	env := []string{
		"HOME=" + b.Path("home"), "TMPDIR=" + b.Path("tmp"), "PATH=" + strings.Join(path, ":"), "USER=" + name,
		"LOGNAME=" + name, "SHELL=/bin/bash", "LANG=" + lang, "TERM=dumb", "NO_COLOR=1", "PAGER=cat", "GIT_TERMINAL_PROMPT=0",
	}
	if proxyURL != "" {
		for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
			env = append(env, k+"="+proxyURL)
		}
		env = append(env, "NO_PROXY=localhost,127.0.0.1,::1", "no_proxy=localhost,127.0.0.1,::1")
	}
	return env
}

// Result is how a command ended.
type Result struct {
	Output   string
	Exit     int
	TimedOut bool
}

// maxOutput is how much of a command's output a result keeps, half from the start and half from the end.
const maxOutput = 30000

// Exec runs a bash command in workspace/ under the sandbox. The output mixes stdout and stderr.
func (b *Box) Exec(ctx context.Context, command string, timeout time.Duration) (Result, error) {
	shell := "/bin/bash"
	if _, err := os.Stat(shell); err != nil {
		shell = "/bin/sh"
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd, err := sandbox.Command(runCtx, b.kind, b.policy, b.Path("workspace"), b.env, []string{shell, "-c", command})
	if err != nil {
		return Result{}, err
	}
	out := &capped{limit: maxOutput}
	cmd.Stdin = nil
	cmd.Stdout, cmd.Stderr = out, out
	// a background process the command left behind can hold the output open, WaitDelay cuts it off
	cmd.WaitDelay = 3 * time.Second
	err = cmd.Run()
	res := Result{Output: out.String(), Exit: 0}
	if cmd.ProcessState != nil {
		res.Exit = cmd.ProcessState.ExitCode()
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		res.TimedOut = true
		return res, nil
	}
	if ctx.Err() != nil {
		return res, context.Cause(ctx)
	}
	if _, ok := errors.AsType[*exec.ExitError](err); err != nil && !ok && !errors.Is(err, exec.ErrWaitDelay) {
		return res, err
	}
	return res, nil
}

// capped keeps the start and the end of a stream.
type capped struct {
	limit int
	head  bytes.Buffer
	tail  []byte
	total int
}

func (c *capped) Write(p []byte) (int, error) {
	n := len(p)
	c.total += n
	if room := c.limit/2 - c.head.Len(); room > 0 {
		k := min(room, len(p))
		c.head.Write(p[:k])
		p = p[k:]
	}
	if len(p) > 0 {
		c.tail = append(c.tail, p...)
		if over := len(c.tail) - c.limit/2; over > 0 {
			c.tail = c.tail[over:]
		}
	}
	return n, nil
}

func (c *capped) String() string {
	if c.total <= c.head.Len()+len(c.tail) {
		return c.head.String() + string(c.tail)
	}
	skipped := c.total - c.head.Len() - len(c.tail)
	return fmt.Sprintf("%s\n[... %d bytes cut ...]\n%s", c.head.String(), skipped, c.tail)
}

// rel turns a path the agent gave into a path inside the box. It accepts paths relative to the box and absolute
// paths below it.
func (b *Box) rel(path string) (string, error) {
	p := filepath.Clean(path)
	if filepath.IsAbs(p) {
		r, err := filepath.Rel(b.Root, p)
		if err != nil || !filepath.IsLocal(r) {
			if p == b.Root {
				return ".", nil
			}
			return "", fmt.Errorf("%s is outside the box %s", path, b.Root)
		}
		return r, nil
	}
	if p == "." || filepath.IsLocal(p) {
		return p, nil
	}
	return "", fmt.Errorf("%s leaves the box", path)
}

// ReadFile reads a file of the box. offset (1-based) and limit select lines, 0 means from the start and up to 2000.
func (b *Box) ReadFile(path string, offset, limit int) (string, error) {
	p, err := b.rel(path)
	if err != nil {
		return "", err
	}
	data, err := b.root.ReadFile(p)
	if err != nil {
		return "", err
	}
	if !utf8Text(data) {
		return fmt.Sprintf("%s is a binary file of %d bytes.", path, len(data)), nil
	}
	lines := strings.Split(string(data), "\n")
	offset = max(offset, 1)
	if limit <= 0 {
		limit = 2000
	}
	if offset > len(lines) {
		return fmt.Sprintf("%s has %d lines.", path, len(lines)), nil
	}
	end := min(offset-1+limit, len(lines))
	var out strings.Builder
	for i := offset - 1; i < end; i++ {
		fmt.Fprintf(&out, "%d\t%s\n", i+1, lines[i])
	}
	if end < len(lines) {
		fmt.Fprintf(&out, "[%d more lines, read on with offset %d]\n", len(lines)-end, end+1)
	}
	return out.String(), nil
}

func utf8Text(b []byte) bool {
	sample := b[:min(len(b), 8000)]
	return !bytes.ContainsRune(sample, 0)
}

// WriteFile writes a file of the box, creating its directories.
func (b *Box) WriteFile(path, content string) error {
	p, err := b.rel(path)
	if err != nil {
		return err
	}
	if err := b.root.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return b.root.WriteFile(p, []byte(content), 0o644)
}

// List lists a directory of the box, two levels deep.
func (b *Box) List(path string) (string, error) {
	p, err := b.rel(path)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	err = fs.WalkDir(b.root.FS(), p, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		depth := strings.Count(strings.TrimPrefix(name, p), "/")
		if name == p {
			return nil
		}
		if d.IsDir() {
			fmt.Fprintf(&out, "%s/\n", name)
			if depth >= 2 {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(&out, "%s  %d bytes\n", name, info.Size())
		return nil
	})
	if out.Len() == 0 && err == nil {
		return p + " is empty.", nil
	}
	return out.String(), err
}

// Network lists the connections the box's commands tried, allowed or not.
func (b *Box) Network() []netproxy.Entry {
	if b.proxy == nil {
		return nil
	}
	return b.proxy.Entries()
}

// Save copies outputs/ to outputs and replaces the directory memory with memory/. maxBytes limits each copy.
func (b *Box) Save(outputs, memory string, maxBytes int64) error {
	if err := os.MkdirAll(outputs, 0o750); err != nil {
		return err
	}
	outErr := copyTree(outputs, b.sub("outputs"), maxBytes)
	next := memory + ".next"
	_ = os.RemoveAll(next)
	if err := os.MkdirAll(next, 0o750); err != nil {
		return errors.Join(outErr, err)
	}
	if err := copyTree(next, b.sub("memory"), maxBytes); err != nil {
		return errors.Join(outErr, err, os.RemoveAll(next))
	}
	old := memory + ".old"
	_ = os.RemoveAll(old)
	if err := os.Rename(memory, old); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(outErr, err)
	}
	return errors.Join(outErr, os.Rename(next, memory), os.RemoveAll(old))
}

func (b *Box) sub(dir string) fs.FS {
	// fs.Sub fails only for invalid names, and dir is one of Dirs
	sub, _ := fs.Sub(b.root.FS(), dir)
	return sub
}

// Close stops the proxy. The network log stays readable.
func (b *Box) Close() error {
	var errs []error
	if b.proxy != nil {
		errs = append(errs, b.proxy.Close())
	}
	if b.root != nil {
		errs = append(errs, b.root.Close())
		b.root = nil
	}
	return errors.Join(errs...)
}

// Remove deletes the box.
func (b *Box) Remove() error { return os.RemoveAll(b.Root) }

var errTooLarge = errors.New("the files are larger than the limit")

// copyTree copies the regular files and directories of src into dst. Symbolic links and other special files are
// skipped, so a link an agent made can't copy a host file out. maxBytes limits the total, 0 means no limit.
func copyTree(dst string, src fs.FS, maxBytes int64) error {
	var total int64
	return fs.WalkDir(src, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(dst, filepath.FromSlash(name))
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o750)
		case !d.Type().IsRegular():
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if total += info.Size(); maxBytes > 0 && total > maxBytes {
			return errTooLarge
		}
		in, err := src.Open(name)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm()|0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		return errors.Join(err, out.Close())
	})
}

// Kind picks the sandbox for name (auto, bwrap, seatbelt or none) and checks that it works.
func Kind(ctx context.Context, name string) (sandbox.Kind, error) {
	k := sandbox.Kind(name)
	if name == "auto" {
		k = sandbox.Default()
	}
	if !slices.Contains([]sandbox.Kind{sandbox.Bwrap, sandbox.Seatbelt, sandbox.None}, k) {
		return "", fmt.Errorf("no sandbox for %s", runtime.GOOS)
	}
	return k, sandbox.Available(ctx, k)
}
