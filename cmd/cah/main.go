// Command cah is the central agent hub. It starts AI agents in isolated boxes when their triggers fire, and gives
// them only the tools their configuration lists.
package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	mcpframework "github.com/myoo-ai/mcp-framework"

	"github.com/myoo-ai/cah/internal/box"
	"github.com/myoo-ai/cah/internal/config"
	"github.com/myoo-ai/cah/internal/hub"
	"github.com/myoo-ai/cah/internal/login"
	"github.com/myoo-ai/cah/internal/sandbox"
	"github.com/myoo-ai/cah/internal/store"
	"github.com/myoo-ai/cah/internal/web"
)

var version = "dev"

const usage = `usage: cah <command> [flags]

  serve      run the hub: triggers, the web pages and the MCP endpoint
  run        run an agent once and print what it does
  check      validate the configuration and show what each agent is exposed to
  doctor     check that the sandbox isolates commands
  login      sign the hub in to a Claude, ChatGPT (Codex) or Google (Antigravity) subscription
  logout     forget a sign-in
  token      make a token for the web pages and the MCP endpoint
  version    print the version

Every command except token and version reads hub.yml, from -c or $CAH_CONFIG.`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case sandbox.RelayCommand:
		os.Exit(sandbox.RunRelay(args))
	case "__connect":
		err = connect(args)
	case "serve":
		err = serve(args)
	case "run":
		err = runOnce(args)
	case "check":
		err = check(args)
	case "doctor":
		err = doctor(args)
	case "login":
		err = signIn(args)
	case "logout":
		err = signOut(args)
	case "token":
		err = token(args)
	case "version":
		fmt.Println(version)
	case "-h", "--help", "help":
		fmt.Println(usage)
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "cah:", err)
		os.Exit(1)
	}
}

func flags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	path := fs.String("c", cmp.Or(os.Getenv("CAH_CONFIG"), "hub.yml"), "path of hub.yml")
	return fs, path
}

func open(ctx context.Context, path string, log *slog.Logger) (*hub.Hub, func() error, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, nil, err
	}
	kind, err := box.Kind(ctx, cfg.Sandbox)
	if err != nil {
		return nil, nil, fmt.Errorf("sandbox %s: %w", cfg.Sandbox, err)
	}
	if err := os.MkdirAll(cfg.Data, 0o700); err != nil {
		return nil, nil, err
	}
	st, err := store.Open(ctx, filepath.Join(cfg.Data, "cah.db"))
	if err != nil {
		return nil, nil, err
	}
	self, err := os.Executable()
	if err == nil {
		self, err = filepath.EvalSymlinks(self)
	}
	if err != nil {
		return nil, nil, errors.Join(err, st.Close())
	}
	h := hub.New(cfg, st, kind, self, log)
	if err := h.Prepare(ctx); err != nil {
		return nil, nil, errors.Join(err, st.Close())
	}
	return h, st.Close, nil
}

func serve(args []string) error {
	fs, path := flags("serve")
	_ = fs.Parse(args)
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	h, closeStore, err := open(ctx, *path, log)
	if err != nil {
		return err
	}
	defer closeStore()
	srv := &http.Server{Addr: h.Config.Listen, Handler: web.New(h, version), ReadHeaderTimeout: 10 * time.Second}
	h.Schedule(ctx)
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("cah listening", "addr", h.Config.Listen, "agents", len(h.Config.Agents), "version", version)
	select {
	case err = <-errc:
	case <-ctx.Done():
	}
	h.Stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = errors.Join(err, srv.Shutdown(shutdown))
	h.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// runOnce runs an agent in the foreground. The input comes from the arguments, or from stdin without them.
func runOnce(args []string) error {
	fs, path := flags("run")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		return errors.New("usage: cah run [-c hub.yml] AGENT [INPUT]")
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	h, closeStore, err := open(ctx, *path, log)
	if err != nil {
		return err
	}
	defer closeStore()
	input := strings.Join(fs.Args()[1:], " ")
	if input == "" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		input = string(b)
	}
	r, err := h.Dispatch(ctx, hub.Request{Agent: fs.Arg(0), Trigger: "cah run", Input: input})
	if err != nil {
		return err
	}
	events, unsubscribe, ok := h.Subscribe(r.ID)
	defer unsubscribe()
	fmt.Fprintf(os.Stderr, "run %s\n", r.ID)
	if ok {
		go func() {
			<-ctx.Done()
			h.Cancel(r.ID)
		}()
		for e := range events {
			printEvent(os.Stderr, e)
		}
	}
	h.Wait()
	r, err = h.Store.GetRun(context.WithoutCancel(ctx), r.ID)
	if err != nil {
		return err
	}
	fmt.Println(r.Summary)
	if r.Status != store.Done {
		return fmt.Errorf("run %s: %s", r.Status, r.Error)
	}
	return nil
}

func printEvent(w io.Writer, e store.Event) {
	data := string(e.Data)
	if len(data) > 400 {
		data = data[:400] + "..."
	}
	fmt.Fprintf(w, "%s %-11s %s\n", e.Time.Format("15:04:05"), e.Kind, data)
}

func check(args []string) error {
	fs, path := flags("check")
	_ = fs.Parse(args)
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	h := hub.New(cfg, nil, sandbox.None, "", slog.New(slog.DiscardHandler))
	unsigned, err := checkLogins(h)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(cfg.Agents))
	for n := range cfg.Agents {
		names = append(names, n)
	}
	slices.Sort(names)
	lethal := 0
	for _, n := range names {
		a := cfg.Agents[n]
		e := h.Assess(context.Background(), a)
		fmt.Printf("%s\n", n)
		for _, part := range []struct {
			label   string
			reasons []string
		}{{"private data", e.Private}, {"untrusted content", e.Untrusted}, {"external communication", e.External}, {"not checked", e.Unknown}} {
			if len(part.reasons) > 0 {
				fmt.Printf("  %s: %s\n", part.label, strings.Join(part.reasons, ", "))
			}
		}
		if e.Lethal() {
			lethal++
			if a.AllowTrifecta {
				fmt.Println("  all three parts of the lethal trifecta, allowed by allow_trifecta")
			} else {
				fmt.Println("  all three parts of the lethal trifecta, runs are refused")
			}
		}
	}
	if lethal > 0 {
		return fmt.Errorf("%d agent(s) combine private data, untrusted content and external communication", lethal)
	}
	if unsigned > 0 {
		return fmt.Errorf("%d model(s) need a sign-in, see cah login", unsigned)
	}
	return nil
}

// checkLogins prints the sign-in of each model that uses a subscription and counts the models agents use without one.
func checkLogins(h *hub.Hub) (int, error) {
	used := map[string]bool{}
	for _, a := range h.Config.Agents {
		used[a.Model] = true
	}
	names := slices.Sorted(maps.Keys(h.Config.Models))
	unsigned := 0
	for _, n := range names {
		m := h.Config.Models[n]
		if !slices.Contains(login.Providers, m.Provider) {
			continue
		}
		a, err := h.Logins.Account(m.Provider)
		switch {
		case err != nil:
			return 0, err
		case a == nil:
			if used[n] {
				unsigned++
			}
			fmt.Printf("model %s: %s, not signed in, run cah login %s\n", n, m.Provider, m.Provider)
		default:
			fmt.Printf("model %s: %s, signed in as %s\n", n, m.Provider, cmp.Or(a.Email, a.AccountID))
		}
	}
	return unsigned, nil
}

func doctor(args []string) error {
	fs, path := flags("doctor")
	_ = fs.Parse(args)
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	ctx := context.Background()
	kind, err := box.Kind(ctx, cfg.Sandbox)
	if err != nil {
		return err
	}
	if kind == sandbox.None {
		return errors.New("the sandbox is none, commands of agents run without isolation")
	}
	root, err := os.MkdirTemp("", "cah-doctor-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return err
	}
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + root, "TMPDIR=" + root}
	hidden := hub.New(cfg, nil, kind, "", slog.New(slog.DiscardHandler)).Hidden()
	probes, err := sandbox.SelfTest(ctx, kind, sandbox.Policy{Root: root, Hide: hidden}, env)
	if err != nil {
		return err
	}
	escaped := 0
	for _, p := range probes {
		state := "contained"
		if p.Escaped {
			state, escaped = "ESCAPED", escaped+1
		}
		fmt.Printf("%-9s %s %s\n", state, p.Name, p.Detail)
	}
	if escaped > 0 {
		return fmt.Errorf("%d probe(s) escaped the %s sandbox", escaped, kind)
	}
	fmt.Printf("%s isolates commands of agents\n", kind)
	return nil
}

func token(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: cah token NAME")
	}
	t := mcpframework.NewToken("cah_")
	fmt.Printf("token: %s\n\nAdd it to hub.yml:\n\ntokens:\n  - name: %s\n    hash: %s\n", t, args[0], mcpframework.HashToken(t))
	return nil
}

// connect is ssh's ProxyCommand inside a box. It opens a tunnel to host:port through the proxy in HTTPS_PROXY and
// copies stdin and stdout through it.
func connect(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: cah __connect HOST PORT")
	}
	proxy, err := url.Parse(os.Getenv("HTTPS_PROXY"))
	if err != nil || proxy.Host == "" {
		return errors.New("HTTPS_PROXY is not set, the box has no network")
	}
	conn, err := net.DialTimeout("tcp", proxy.Host, 10*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	target := net.JoinHostPort(args[0], args[1])
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: http.Header{}}
	if proxy.User != nil {
		pass, _ := proxy.User.Password()
		req.SetBasicAuth(proxy.User.Username(), pass)
		req.Header.Set("Proxy-Authorization", req.Header.Get("Authorization"))
		req.Header.Del("Authorization")
	}
	if err := req.Write(conn); err != nil {
		return err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("the proxy refused %s: %s %s", target, resp.Status, strings.TrimSpace(string(body)))
	}
	done := make(chan error, 2)
	go func() {
		_, err := io.Copy(conn, os.Stdin)
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- err
	}()
	go func() {
		_, err := io.Copy(os.Stdout, br)
		done <- err
	}()
	return <-done
}
