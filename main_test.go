package main

import (
	"bytes"
	"flag"
	"strings"
	"testing"
)

func TestHelpRedactsAPIKeyAndShowsAllDefaults(t *testing.T) {
	const secretKey = "super-secret-immich-api-key-99999"
	t.Setenv("IMMICH_API_KEY", secretKey)
	t.Setenv("IMMICH_URL", "https://immich.example.com")

	fs := flag.NewFlagSet("immich-google-photos-import", flag.ContinueOnError)
	fs.String("url", "", "Immich server URL")
	fs.String("api-key", "", "Immich API key")
	fs.Int("concurrency", 4, "Concurrent workers")
	fs.Bool("dry-run", false, "Dry run")
	fs.Bool("override-exif-date", false, "Override EXIF date")

	var buf bytes.Buffer
	printUsage(fs, &buf)
	out := buf.String()

	if strings.Contains(out, secretKey) {
		t.Fatalf("--help output leaked IMMICH_API_KEY:\n%s", out)
	}
	if !strings.Contains(out, "$IMMICH_API_KEY [set, redacted]") {
		t.Errorf("expected redacted api-key indicator in --help, got:\n%s", out)
	}
	if !strings.Contains(out, "(default: false)") {
		t.Errorf("expected boolean default values in --help, got:\n%s", out)
	}
	if !strings.Contains(out, "(default: 4)") {
		t.Errorf("expected int default value in --help, got:\n%s", out)
	}
}
