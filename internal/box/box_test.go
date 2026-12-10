package box

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myoo-ai/cah/internal/sandbox"
)

func TestBoxIsolatesCommands(t *testing.T) {
	kind := sandbox.Default()
	if err := sandbox.Available(t.Context(), kind); err != nil || kind == sandbox.None {
		t.Skipf("no sandbox on this host: %v", err)
	}
	parent := t.TempDir()
	secret := filepath.Join(t.TempDir(), "hub.yml")
	if err := os.WriteFile(secret, []byte("token: x"), 0o600); err != nil {
		t.Fatal(err)
	}
	memory := filepath.Join(t.TempDir(), "memory")
	if err := os.MkdirAll(memory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(memory, "note.txt"), []byte("disk was full on monday"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := Open(Options{Parent: parent, ID: "run1", Kind: kind, Memory: memory, Hide: []string{filepath.Dir(secret)}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Remove()
	defer b.Close()

	tests := []struct {
		command string
		ok      bool
	}{
		{"cat ../memory/note.txt", true},
		{"echo done > ../outputs/result.txt", true},
		{"cat " + secret, false},
		{"echo x > " + filepath.Join(parent, "outside.txt"), false},
		{"curl -sS -m 3 https://example.com", false},
	}
	for _, tt := range tests {
		res, err := b.Exec(t.Context(), tt.command, 20*time.Second)
		if err != nil {
			t.Fatalf("Exec(%q): %v", tt.command, err)
		}
		if ok := res.Exit == 0; ok != tt.ok {
			t.Errorf("Exec(%q) exit %d: %s; want success %v", tt.command, res.Exit, res.Output, tt.ok)
		}
	}

	saved := filepath.Join(t.TempDir(), "outputs")
	if err := b.Save(saved, memory, 1<<20); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(saved, "result.txt")); err != nil || strings.TrimSpace(string(got)) != "done" {
		t.Errorf("saved output = %q, %v", got, err)
	}
}

func TestCappedOutputKeepsBothEnds(t *testing.T) {
	c := &capped{limit: 20}
	_, _ = c.Write([]byte(strings.Repeat("a", 15) + strings.Repeat("b", 30) + "END"))
	got := c.String()
	if !strings.HasPrefix(got, "aaaaaaaaaa") || !strings.HasSuffix(got, "bbbbbbbEND") || !strings.Contains(got, "28 bytes cut") {
		t.Errorf("capped output = %q", got)
	}
}
