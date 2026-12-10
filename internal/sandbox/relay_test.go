package sandbox

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func TestRunRelayForwardsToSocket(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("curl not installed")
	}
	dir := resolvedTempDir(t)
	sock := filepath.Join(dir, "p.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "via socket "+r.URL.Path)
	})}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			t.Errorf("serve on %s: %v", sock, err)
		}
	}()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Errorf("close server: %v", err)
		}
	})

	port := strconv.Itoa(freePort(t))
	out := filepath.Join(dir, "out.txt")
	code := RunRelay([]string{"--listen", "127.0.0.1:" + port, "--to", sock, "--",
		curl, "-sS", "-m", "5", "-o", out, "http://127.0.0.1:" + port + "/hello"})
	if code != 0 {
		t.Fatalf("RunRelay(curl) = %d, want 0", code)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "via socket /hello" {
		t.Errorf("response through relay = %q, want %q", got, "via socket /hello")
	}
}

func TestRunRelayExitCodes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs /bin/sh")
	}
	sock := filepath.Join(resolvedTempDir(t), "none.sock")
	tests := []struct {
		name string
		args []string
		want int
	}{
		{"exit status", []string{"--", "/bin/sh", "-c", "exit 3"}, 3},
		{"killed by signal", []string{"--", "/bin/sh", "-c", "kill -KILL $$"}, 128 + 9},
		{"forwards SIGTERM", []string{"--", "/bin/sh", "-c", `trap "exit 7" TERM; kill -TERM $PPID; sleep 5 & wait`}, 7},
		{"missing command", []string{"--", "/nonexistent/cmd"}, relayFailed},
		{"no command", nil, relayFailed},
		{"unknown flag", []string{"--bogus"}, relayFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"--listen", "127.0.0.1:" + strconv.Itoa(freePort(t)), "--to", sock}, tt.args...)
			if got := RunRelay(args); got != tt.want {
				t.Errorf("RunRelay(%q) = %d, want %d", args, got, tt.want)
			}
		})
	}
}
