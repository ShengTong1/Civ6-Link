package ui

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The about page shows appVersion. It must match the version resource that
// winres.json embeds and the README title, or the shipped exe would show a
// different number than the page.
func TestAboutVersionMatchesResource(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	winres, err := os.ReadFile(filepath.Join(root, "winres", "winres.json"))
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`"(?:file_version|product_version|FileVersion|ProductVersion)"\s*:\s*"([0-9.]+)"`)
	matches := re.FindAllStringSubmatch(string(winres), -1)
	if len(matches) == 0 {
		t.Fatal("winres.json has no version fields")
	}
	for _, m := range matches {
		if !strings.HasPrefix(m[1], appVersion+".") && m[1] != appVersion {
			t.Fatalf("winres.json version %q does not start with appVersion %q", m[1], appVersion)
		}
	}
	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), "CivLink "+appVersion) {
		t.Fatalf("README.md does not name CivLink %s", appVersion)
	}
}

func TestAboutVersionLinePrefersExecutableVersion(t *testing.T) {
	if got := aboutVersionLine(""); !strings.Contains(got, appVersion) || !strings.Contains(got, "windows") {
		t.Fatalf("fallback version line = %q", got)
	}
	if got := aboutVersionLine("9.9.9"); !strings.HasPrefix(got, "版本 9.9.9") {
		t.Fatalf("exe version should win, got %q", got)
	}
}

func TestParseFileVersion(t *testing.T) {
	// Build a VS_FIXEDFILEINFO with signature 0xFEEF04BD and file version 2.0.3.0.
	buf := make([]byte, 0x34+52)
	put := func(off int, v uint32) {
		buf[off] = byte(v)
		buf[off+1] = byte(v >> 8)
		buf[off+2] = byte(v >> 16)
		buf[off+3] = byte(v >> 24)
	}
	put(0x34, 0xFEEF04BD)
	put(0x34+8, 0x00020000) // file version MS: 2.0
	put(0x34+12, 0x00030000)
	if got := parseFileVersion(buf); got != "2.0.3" {
		t.Fatalf("parseFileVersion = %q, want 2.0.3", got)
	}
	// A zero build is dropped; a non-zero build is appended.
	put(0x34+12, 0x00030004)
	if got := parseFileVersion(buf); got != "2.0.3.4" {
		t.Fatalf("parseFileVersion with build = %q, want 2.0.3.4", got)
	}
	if got := parseFileVersion(nil); got != "" {
		t.Fatalf("nil buffer = %q", got)
	}
}

func TestAboutCopyIsPresent(t *testing.T) {
	text := strings.Join(aboutLines(), "\n")
	for _, want := range []string{"CivLink", "MIT", "shengtong", "injciv6", "xaxys", "github.com"} {
		if !strings.Contains(text, want) {
			t.Fatalf("about lines missing %q", want)
		}
	}
	// No URLs are fetched: the page only shows text.
	for _, line := range aboutLines() {
		if strings.HasPrefix(strings.TrimSpace(line), "http") {
			t.Fatalf("about line should be text only, got %q", line)
		}
	}
}
