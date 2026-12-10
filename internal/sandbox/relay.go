package sandbox

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
)

// RelayCommand is the hidden cah subcommand that enters [RunRelay].
const RelayCommand = "__relay"

// relayFailed is the exit code when the relay itself cannot start the command.
const relayFailed = 125

// RunRelay runs the in-sandbox network relay and returns the process exit code.
// args follow RelayCommand: --listen 127.0.0.1:PORT --to /path.sock -- cmd args...
// It forwards every TCP connection on the listen address to the Unix socket,
// runs cmd with inherited stdio, passes SIGINT and SIGTERM on to it, and
// returns its exit code (128+signal when a signal killed it).
func RunRelay(args []string) int {
	fs := flag.NewFlagSet(RelayCommand, flag.ContinueOnError)
	listen := fs.String("listen", "", "TCP address to accept connections on")
	to := fs.String("to", "", "Unix socket to forward connections to")
	if err := fs.Parse(args); err != nil {
		return relayFailed
	}
	argv := fs.Args()
	if *listen == "" || *to == "" || len(argv) == 0 {
		fmt.Fprintln(os.Stderr, "usage: cah "+RelayCommand+" --listen ADDR --to SOCKET -- cmd [args...]")
		return relayFailed
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		fmt.Fprintf(os.Stderr, "relay listen on %s: %v\n", *listen, err)
		return relayFailed
	}
	defer closeQuietly(ln)
	go serveRelay(ln, *to)
	return runChild(argv)
}

func runChild(argv []string) int {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "relay start %s: %v\n", argv[0], err)
		return relayFailed
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case s := <-sigs:
				if err := cmd.Process.Signal(s); err != nil && !errors.Is(err, os.ErrProcessDone) {
					fmt.Fprintf(os.Stderr, "relay forward %v to %s: %v\n", s, argv[0], err)
				}
			case <-done:
				return
			}
		}
	}()
	err := cmd.Wait()
	close(done)
	return exitCode(cmd, err, argv[0])
}

func exitCode(cmd *exec.Cmd, err error, name string) int {
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	if err != nil && cmd.ProcessState.ExitCode() < 0 {
		fmt.Fprintf(os.Stderr, "relay wait for %s: %v\n", name, err)
		return relayFailed
	}
	return cmd.ProcessState.ExitCode()
}

func serveRelay(ln net.Listener, socket string) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				fmt.Fprintf(os.Stderr, "relay accept on %s: %v\n", ln.Addr(), err)
			}
			return
		}
		go relayConn(conn, socket)
	}
}

func relayConn(client net.Conn, socket string) {
	defer closeQuietly(client)
	upstream, err := net.Dial("unix", socket)
	if err != nil {
		fmt.Fprintf(os.Stderr, "relay dial %s: %v\n", socket, err)
		return
	}
	defer closeQuietly(upstream)
	var wg sync.WaitGroup
	wg.Go(func() { pipe(upstream, client) })
	wg.Go(func() { pipe(client, upstream) })
	wg.Wait()
}

// pipe copies src to dst, then half-closes dst so the peer sees EOF.
func pipe(dst, src net.Conn) {
	// A copy error means one side hung up, which ends this connection either way.
	_, _ = io.Copy(dst, src)
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		// The connection may already be gone, and the deferred Close cleans up.
		_ = cw.CloseWrite()
	}
}

func closeQuietly(c io.Closer) {
	// Close errors on a finished relay connection or listener leave nothing to act on.
	_ = c.Close()
}
