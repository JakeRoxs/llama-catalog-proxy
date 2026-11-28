package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/agenttools"
)

const (
	envURL  = "LLAMA_CATALOG_DIAGNOSTICS_URL"
	envKey  = "LLAMA_CATALOG_DIAGNOSTICS_API_KEY"
	testKey = "valid-test-key"
)

// withEnv temporarily sets key to value; an empty value unsets the variable.
// The returned function restores the previous value (or absence) of the
// variable.
func withEnv(t *testing.T, key, value string) func() {
	t.Helper()
	previous, ok := os.LookupEnv(key)
	if value == "" {
		os.Unsetenv(key)
	} else {
		os.Setenv(key, value)
	}
	return func() {
		if ok {
			os.Setenv(key, previous)
		} else {
			os.Unsetenv(key)
		}
	}
}

// captureStderr runs fn with os.Stderr piped into buf and returns fn's return
// value together with everything written to stderr. os.Stderr is restored
// before the function returns, so buf is fully populated.
func captureStderr(t *testing.T, fn func() int) (int, string) {
	t.Helper()
	previous := os.Stderr
	pipe, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() = %v", err)
	}
	os.Stderr = writer
	buf := &bytes.Buffer{}
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(buf, pipe)
		close(done)
	}()
	code := fn()
	writer.Close()
	<-done
	os.Stderr = previous
	return code, buf.String()
}

func TestMissingEnvVarsExit2(t *testing.T) {
	cases := []struct {
		name string
		url  string
		key  string
	}{
		{"both missing", "", ""},
		{"URL only", "http://localhost:8080", ""},
		{"API key only", "", testKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			restoreURL := withEnv(t, envURL, tc.url)
			defer restoreURL()
			restoreKey := withEnv(t, envKey, tc.key)
			defer restoreKey()

			code, stderr := captureStderr(t, func() int {
				return run(context.Background())
			})
			if code != 2 {
				t.Fatalf("run() = %d, want exit code 2", code)
			}
			want := "LLAMA_CATALOG_DIAGNOSTICS_URL and LLAMA_CATALOG_DIAGNOSTICS_API_KEY are required"
			if !strings.Contains(stderr, want) {
				t.Fatalf("stderr = %q, does not contain %q", stderr, want)
			}
		})
	}
}

func TestInvalidEndpointExit2(t *testing.T) {
	restoreKey := withEnv(t, envKey, testKey)
	defer restoreKey()
	endpoints := []string{
		"ftp://example.com",
		"http://user:password@example.com",
		"http://example.com/path",
		"http://example.com?query=1",
		"http://example.com#fragment",
		"file:///tmp/diagnostics",
	}
	for _, endpoint := range endpoints {
		t.Run(endpoint, func(t *testing.T) {
			restoreURL := withEnv(t, envURL, endpoint)
			defer restoreURL()
			code, stderr := captureStderr(t, func() int {
				return run(context.Background())
			})
			if code != 2 {
				t.Fatalf("endpoint %q: run() = %d, want exit code 2", endpoint, code)
			}
			want := "diagnostics endpoint must be an HTTP(S) origin"
			if !strings.Contains(stderr, want) {
				t.Fatalf("endpoint %q: stderr = %q, does not contain %q", endpoint, stderr, want)
			}
		})
	}
}

func TestInvalidAPIKeyExit2(t *testing.T) {
	restoreURL := withEnv(t, envURL, "http://localhost:8080")
	defer restoreURL()
	keys := []string{
		"bad\x7fkey",
		strings.Repeat("a", 4097),
	}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			restoreKey := withEnv(t, envKey, key)
			defer restoreKey()
			code, stderr := captureStderr(t, func() int {
				return run(context.Background())
			})
			if code != 2 {
				t.Fatalf("key %q: run() = %d, want exit code 2", key, code)
			}
			if !strings.Contains(stderr, "diagnostics API key") {
				t.Fatalf("key %q: stderr = %q, does not contain %q", key, stderr, "diagnostics API key")
			}
		})
	}
}

func TestValidConfigProducesServer(t *testing.T) {
	restoreURL := withEnv(t, envURL, "http://localhost:8080")
	defer restoreURL()
	restoreKey := withEnv(t, envKey, testKey)
	defer restoreKey()

	endpoint := os.Getenv(envURL)
	apiKey := os.Getenv(envKey)
	server, err := agenttools.NewServer(endpoint, apiKey)
	if err != nil {
		t.Fatalf("agenttools.NewServer(%q, %q) = %v, want nil", endpoint, apiKey, err)
	}
	if server == nil {
		t.Fatal("agenttools.NewServer returned a nil server")
	}
}
