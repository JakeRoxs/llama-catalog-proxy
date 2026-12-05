package modelconfig

import (
	"strings"
	"testing"
)

func TestRewriteCommandPreservesUnchangedArguments(t *testing.T) {
	command := "llama-server --port ${PORT} --host 0.0.0.0 --parallel 1 --reasoning-preserve --flash-attn on --fit on --fit-ctx 262144 --fit-target 120 --cache-type-k q4_0 --cache-type-v q4_0 --cache-ram 4096 -lv 4 -m /models/example.gguf"
	fit, ctx, cache := false, int32(8192), int32(-1)
	got, err := RewriteCommand(command, CommandSettings{Fit: &fit, FitContext: &ctx, CacheRAM: &cache})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(command, "--fit on --fit-ctx 262144", "--fit off --fit-ctx 8192", 1)
	want = strings.Replace(want, "--cache-ram 4096", "--cache-ram -1", 1)
	if got != want {
		t.Fatalf("unexpected edited command: %q", got)
	}
}

func TestRewriteCommandRejectsAmbiguousOrUnsafeCommands(t *testing.T) {
	ctx := int32(4096)
	tests := []struct {
		name    string
		command string
	}{
		{"duplicate aliases", "llama-server -c 8192 --ctx-size 1024"},
		{"ambiguous unknown option value", "llama-server --other --ctx-size 8192 -c 4096"},
		{"absent option", "llama-server --port ${PORT}"},
		{"shell operator", "llama-server -c 8192; other"},
		{"command substitution", "llama-server -c $(value)"},
		{"quoted command", "llama-server -m 'model name' -c 8192"},
		{"quoted non-model value", "llama-server --host '/models/model.gguf' -c 8192"},
		{"invalid GPU layers", "llama-server --gpu-layers bad -c 8192"},
		{"wrong executable", "wrapper -c 8192"},
		{"environment expansion", "llama-server -c ${SIZE}"},
		{"invalid numeric", "llama-server -c invalid"},
		{"missing argument", "llama-server -c --port 8080"},
		{"oversized", strings.Repeat("x", maxCommandBytes+1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RewriteCommand(tt.command, CommandSettings{ContextSize: &ctx})
			if err == nil || got != "" {
				t.Fatalf("unexpected result: %q, %v", got, err)
			}
		})
	}
}

func TestRewriteCommandPreservesUnknownSafeLlamaFlags(t *testing.T) {
	ctx := int32(16384)
	command := "llama-server --chat-template-file /templates/chat.jinja --metal --fast --other=value --ctx-size=8192"
	got, err := RewriteCommand(command, CommandSettings{ContextSize: &ctx})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(command, "--ctx-size=8192", "--ctx-size=16384", 1)
	if got != want {
		t.Fatalf("unknown pass-through flags changed: got %q want %q", got, want)
	}
}

func TestRewriteCommandRequiresValidExplicitSettings(t *testing.T) {
	bad := int32(-2)
	if _, err := RewriteCommand("llama-server --cache-ram 4", CommandSettings{CacheRAM: &bad}); err == nil {
		t.Fatal("accepted invalid cache RAM")
	}
	if _, err := RewriteCommand("llama-server -c 4", CommandSettings{}); err == nil {
		t.Fatal("accepted empty change")
	}
}

func TestRewriteCommandBatchAndUbatchAliases(t *testing.T) {
	value := int32(512)
	tests := []struct {
		name     string
		command  string
		settings CommandSettings
		want     string
	}{
		{"short batch alias", "llama-server -b 1024", CommandSettings{Batch: &value}, "llama-server -b 512"},
		{"long batch alias", "llama-server --batch-size 1024", CommandSettings{Batch: &value}, "llama-server --batch-size 512"},
		{"short ubatch alias", "llama-server -ub 256", CommandSettings{Ubatch: &value}, "llama-server -ub 512"},
		{"long ubatch alias", "llama-server --ubatch-size 256", CommandSettings{Ubatch: &value}, "llama-server --ubatch-size 512"},
		{"both settings", "llama-server -b 2048 -ub 1024", CommandSettings{Batch: &value, Ubatch: &value}, "llama-server -b 512 -ub 512"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RewriteCommand(tt.command, tt.settings)
			if err != nil || got != tt.want {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestRewriteCommandBatchPolicyRange(t *testing.T) {
	for _, value := range []int32{0, -1, 4097, 100000} {
		invalid := value
		if _, err := RewriteCommand("llama-server -b 512", CommandSettings{Batch: &invalid}); err == nil {
			t.Fatalf("accepted out-of-range batch %d", value)
		}
		if _, err := RewriteCommand("llama-server -ub 512", CommandSettings{Ubatch: &invalid}); err == nil {
			t.Fatalf("accepted out-of-range ubatch %d", value)
		}
	}
	for _, value := range []int32{1, 4096} {
		valid := value
		if _, err := RewriteCommand("llama-server -b 512", CommandSettings{Batch: &valid}); err != nil {
			t.Fatalf("rejected boundary batch %d: %v", value, err)
		}
	}
}

func TestRewriteCommandRejectsInvalidExistingBatchValues(t *testing.T) {
	tests := []struct {
		command  string
		settings CommandSettings
	}{
		{"llama-server -b 0", func() CommandSettings { v := int32(512); return CommandSettings{Batch: &v} }()},
		{"llama-server --batch-size -1", func() CommandSettings { v := int32(512); return CommandSettings{Batch: &v} }()},
		{"llama-server -b 4097", func() CommandSettings { v := int32(512); return CommandSettings{Batch: &v} }()},
		{"llama-server -ub 5000", func() CommandSettings { v := int32(512); return CommandSettings{Ubatch: &v} }()},
	}
	for _, tt := range tests {
		if _, err := RewriteCommand(tt.command, tt.settings); err == nil {
			t.Fatalf("accepted invalid existing value: %q", tt.command)
		}
	}
}

func TestRewriteCommandPreservesUnrelatedBatchNeighbors(t *testing.T) {
	value := int32(2048)
	command := "llama-server --host 0.0.0.0 --parallel 1 -b 1024 -lv 4 -m /models/example.gguf"
	got, err := RewriteCommand(command, CommandSettings{Batch: &value})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(command, "-b 1024", "-b 2048", 1)
	if got != want {
		t.Fatalf("unexpected edited command: %q", got)
	}
}

func TestRewriteCommandParallelValues(t *testing.T) {
	auto := int32(-1)
	got, err := RewriteCommand("llama-server --parallel 4", CommandSettings{Parallel: &auto})
	if err != nil || got != "llama-server --parallel -1" {
		t.Fatalf("auto parallel edit: got %q, %v", got, err)
	}
	slots := int32(2)
	got, err = RewriteCommand("llama-server --parallel 4 --host 0.0.0.0", CommandSettings{Parallel: &slots})
	if err != nil || got != "llama-server --parallel 2 --host 0.0.0.0" {
		t.Fatalf("slot count edit: got %q, %v", got, err)
	}
	for _, invalid := range []int32{0, -2, -100} {
		value := invalid
		if _, err := RewriteCommand("llama-server --parallel 4", CommandSettings{Parallel: &value}); err == nil {
			t.Fatalf("accepted invalid parallel %d", invalid)
		}
	}
}

func TestRewriteCommandRejectsInvalidExistingParallelValues(t *testing.T) {
	value := int32(2)
	for _, command := range []string{
		"llama-server --parallel 0",
		"llama-server --parallel -2",
	} {
		if _, err := RewriteCommand(command, CommandSettings{Parallel: &value}); err == nil {
			t.Fatalf("accepted invalid existing value: %q", command)
		}
	}
}
