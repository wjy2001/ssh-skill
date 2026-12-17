package audit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ssh-skill/internal/types"
)

func TestLogAppendsJSONLInOrder(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "audit.log")

	logger, err := NewLogger(logPath)
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}

	want := []types.AuditEntry{
		{ServerID: "first", Command: "echo one\necho two", StdoutLen: 8},
		{ServerID: "second", Action: "test", DurationMs: 320},
	}
	for i := range want {
		if err := logger.Log(&want[i]); err != nil {
			t.Fatalf("Log entry %d: %v", i+1, err)
		}
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}

	lines := strings.Split(string(data), "\n")
	if len(lines) != len(want)+1 || lines[len(want)] != "" {
		t.Fatalf("expected %d newline-terminated JSON lines, got %q", len(want), data)
	}

	for i, entry := range want {
		var got types.AuditEntry
		if err := json.Unmarshal([]byte(lines[i]), &got); err != nil {
			t.Fatalf("parse line %d: %v", i+1, err)
		}
		if got != entry {
			t.Errorf("line %d: got %+v, want %+v", i+1, got, entry)
		}
	}
}

func TestConcurrentLogging(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "audit.log")

	logger, err := NewLogger(logPath)
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}

	const goroutines = 10
	done := make(chan bool, goroutines)

	for g := 0; g < goroutines; g++ {
		go func(id int) {
			entry := &types.AuditEntry{
				Timestamp: "2026-07-02T15:30:45Z",
				ServerID:  "test",
				Command:   "cmd",
			}
			if err := logger.Log(entry); err != nil {
				t.Errorf("goroutine %d: Log: %v", id, err)
			}
			done <- true
		}(g)
	}

	for g := 0; g < goroutines; g++ {
		<-done
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != goroutines {
		t.Fatalf("expected %d lines, got %d (possible data race)", goroutines, len(lines))
	}
}
