package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRunVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"version"}, &stdout, &stderr); code != 0 {
		t.Fatalf("version exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"inote-server 0.1.0\n", "api_version v1\n", "schema_version "} {
		if !strings.Contains(out, want) {
			t.Errorf("version output %q missing %q", out, want)
		}
	}
	if stderr.Len() != 0 {
		t.Errorf("version wrote to stderr: %q", stderr.String())
	}
}

func TestRunUsageErrors(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantStderr string
	}{
		{"backup without subcommand", []string{"backup"}, "usage: inote-server backup run"},
		{"backup unknown subcommand", []string{"backup", "nope"}, "usage: inote-server backup run"},
		{"backup extra arg", []string{"backup", "run", "extra"}, "unexpected argument"},
		{"restore missing flags", []string{"restore"}, "--from-s3 and --to are required"},
		{"restore missing to", []string{"restore", "--from-s3", "latest"}, "--from-s3 and --to are required"},
		{"restore missing from", []string{"restore", "--to", "out.db"}, "--from-s3 and --to are required"},
		{"restore unknown flag", []string{"restore", "--bogus"}, "flag provided but not defined"},
		{"restore extra arg", []string{"restore", "--from-s3", "latest", "--to", "out.db", "extra"}, "unexpected argument"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tt.args, &stdout, &stderr)
			if code == 0 {
				t.Errorf("%v exit code = 0, want non-zero", tt.args)
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("%v stderr = %q, want substring %q", tt.args, stderr.String(), tt.wantStderr)
			}
			if strings.Contains(stderr.String(), "not implemented") {
				t.Errorf("%v stderr still mentions not implemented: %q", tt.args, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("%v wrote to stdout: %q", tt.args, stdout.String())
			}
		})
	}
}

func TestRunUnknownCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"bogus"}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("unknown command exit code = 0, want non-zero")
	}
	errOut := stderr.String()
	if !strings.Contains(errOut, `unknown command "bogus"`) {
		t.Errorf("stderr = %q, want unknown command message", errOut)
	}
	if !strings.Contains(errOut, "usage:") {
		t.Errorf("stderr = %q, want usage line", errOut)
	}
	if stdout.Len() != 0 {
		t.Errorf("unknown command wrote to stdout: %q", stdout.String())
	}
}

func TestServeRejectsInvalidConfig(t *testing.T) {
	// Neither INOTE_TOKEN nor INOTE_TOKEN_FILE is set: serve must fail fast
	// without binding a port.
	t.Setenv("INOTE_TOKEN", "")
	t.Setenv("INOTE_TOKEN_FILE", "")
	t.Setenv("INOTE_ADDR", "127.0.0.1:0")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"serve"}, &stdout, &stderr); code == 0 {
		t.Fatalf("serve with missing token exit code = 0, want non-zero")
	}
	if strings.TrimSpace(stderr.String()) == "" {
		t.Errorf("serve with invalid config wrote nothing to stderr")
	}
}
