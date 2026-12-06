//go:build linux

package modelconfig

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestPreviewTargetOnlyReadsConfiguredRegularFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	data := []byte("models:\n  model:\n    cmd: llama-server -c 1024\n")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	size := int32(4096)
	preview, err := PreviewTarget(dir, "config.yaml", "local", "model", CommandSettings{ContextSize: &size})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(preview.candidate), "-c 4096") {
		t.Fatal("preview did not use configured file")
	}
	current, err := os.ReadFile(path)
	if err != nil || string(current) != string(data) {
		t.Fatalf("preview changed source file: %v", err)
	}
	for _, file := range []string{"../config.yaml", ".", "..", "sub/file.yaml", `sub\file.yaml`} {
		if _, err := PreviewTarget(dir, file, "local", "model", CommandSettings{ContextSize: &size}); err == nil {
			t.Fatalf("accepted unsafe filename %q", file)
		}
	}
}

func TestPreviewTargetRejectsSymlinksAndSpecialFiles(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	path := filepath.Join(other, "secret.yaml")
	if err := os.WriteFile(path, []byte("models: {}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(dir, "link.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo.yaml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "large.yaml"), []byte(strings.Repeat("x", maxConfigBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	size := int32(1)
	for _, name := range []string{"link.yaml", "fifo.yaml", "large.yaml", "missing.yaml"} {
		t.Run(name, func(t *testing.T) {
			if _, err := PreviewTarget(dir, name, "local", "model", CommandSettings{ContextSize: &size}); err == nil {
				t.Fatal("accepted unsafe target")
			}
			if _, err := ReadSettingsTarget(dir, name, "local", "model"); err == nil {
				t.Fatal("read accepted unsafe target")
			}
		})
	}
}

func TestReadMacroMetadataTargetReadsConfiguredRegularFile(t *testing.T) {
	dir := t.TempDir()
	input := "macros:\n  base: 'llama-server --port ${PORT}'\n  ctx: 8192\nmodels:\n  model:\n    cmd: 'llama-server -c ${ctx}'\n"
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ReadMacroMetadataTarget(dir, "config.yaml", "local", "model")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.TargetID != "local" || snapshot.ModelID != "model" {
		t.Fatalf("identity mismatch: %+v", snapshot)
	}
	if snapshot.Coverage != MacroMetadataCoverageDependenciesAndUseSites {
		t.Fatalf("coverage = %q", snapshot.Coverage)
	}
	if len(snapshot.Definitions) != 2 {
		t.Fatalf("definitions = %d, want 2", len(snapshot.Definitions))
	}
	// Verify no declaration value is exposed in the snapshot.
	public, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	text := string(public)
	for _, secret := range []string{"llama-server", "${PORT}", "8192"} {
		if strings.Contains(text, secret) {
			t.Fatalf("metadata exposed declaration value %q: %s", secret, text)
		}
	}
	// Source file is unchanged after reading.
	current, err := os.ReadFile(path)
	if err != nil || string(current) != input {
		t.Fatalf("read changed source file: %v", err)
	}
}

func TestReadMacroMetadataTargetRejectsUnsafeFilenames(t *testing.T) {
	dir := t.TempDir()
	input := "macros: {base: x}\nmodels: {model: {cmd: x}}\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../config.yaml", ".", "..", "sub/config.yaml", `sub\config.yaml`} {
		t.Run(name, func(t *testing.T) {
			if _, err := ReadMacroMetadataTarget(dir, name, "local", "model"); err == nil {
				t.Fatal("accepted unsafe filename")
			}
		})
	}
}

func TestReadMacroMetadataTargetRejectsSymlinksAndSpecialFiles(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	input := "macros: {base: x}\nmodels: {model: {cmd: x}}\n"
	if err := os.WriteFile(filepath.Join(other, "real.yaml"), []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "real.yaml"), filepath.Join(dir, "link.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo.yaml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "large.yaml"), []byte(strings.Repeat("x", maxConfigBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"link.yaml", "fifo.yaml", "large.yaml", "missing.yaml"} {
		t.Run(name, func(t *testing.T) {
			if _, err := ReadMacroMetadataTarget(dir, name, "local", "model"); err == nil {
				t.Fatal("accepted unsafe target")
			}
		})
	}
}
