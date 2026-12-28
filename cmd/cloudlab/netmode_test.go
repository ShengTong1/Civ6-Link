package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"

	cloudrelay "civlink/core/relay"
)

// syncBuffer is a goroutine-safe bytes.Buffer for capturing runHost/runGuest
// output across goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// writeCredentialFile writes a credential as lowercase hex to path (0600).
func writeCredentialFile(path string, c cloudrelay.Credential) error {
	return os.WriteFile(path, []byte(hex.EncodeToString(c[:])+"\n"), 0o600)
}

func readFileString(path string) (string, error) {
	b, err := os.ReadFile(path)
	return string(b), err
}

func trimSpace(s string) string { return strings.TrimSpace(s) }

// parseSummaryLine extracts the JSON summary emitted by runHost/runGuest in
// JSON mode (the last line of the captured output).
func parseSummaryLine(t *testing.T, out string) summary {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "{") {
			var s summary
			if err := json.Unmarshal([]byte(line), &s); err != nil {
				t.Fatalf("parse summary JSON %q: %v", line, err)
			}
			return s
		}
	}
	t.Fatalf("no JSON summary line in output:\n%s", out)
	return summary{}
}
