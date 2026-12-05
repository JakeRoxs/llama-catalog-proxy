package modelconfig

import (
	"strings"
	"testing"
)

// TestCreationTypedSettingsExplicitSettingsPreserved exercises the typed
// command-setting branches added to CreationCommandInput through the exported
// BuildCreationCommand API. Each case supplies one setting and asserts the
// generated command preserves the flag, symbol, and exact value.
func TestCreationTypedSettingsExplicitSettingsPreserved(t *testing.T) {
	int32Ptr := func(v int32) *int32 { return &v }
	strPtr := func(v string) *string { return &v }
	tests := []struct {
		name     string
		settings CommandSettings
		want     string
		option   CreationOption
	}{
		{
			name:     "batch",
			settings: CommandSettings{Batch: int32Ptr(512)},
			want:     "--batch-size 512",
			option:   CreationOption{Name: "batch", Value: "512"},
		},
		{
			name:     "ubatch",
			settings: CommandSettings{Ubatch: int32Ptr(256)},
			want:     "--ubatch-size 256",
			option:   CreationOption{Name: "ubatch", Value: "256"},
		},
		{
			name:     "batch boundary minimum",
			settings: CommandSettings{Batch: int32Ptr(1)},
			want:     "--batch-size 1",
			option:   CreationOption{Name: "batch", Value: "1"},
		},
		{
			name:     "batch boundary maximum",
			settings: CommandSettings{Batch: int32Ptr(4096)},
			want:     "--batch-size 4096",
			option:   CreationOption{Name: "batch", Value: "4096"},
		},
		{
			name:     "parallel auto",
			settings: CommandSettings{Parallel: int32Ptr(-1)},
			want:     "--parallel -1",
			option:   CreationOption{Name: "parallel", Value: "-1"},
		},
		{
			name:     "parallel positive",
			settings: CommandSettings{Parallel: int32Ptr(4)},
			want:     "--parallel 4",
			option:   CreationOption{Name: "parallel", Value: "4"},
		},
		{
			name:     "flash_attn auto",
			settings: CommandSettings{FlashAttn: strPtr("auto")},
			want:     "--flash-attn auto",
			option:   CreationOption{Name: "flash_attn", Value: "auto"},
		},
		{
			name:     "flash_attn on",
			settings: CommandSettings{FlashAttn: strPtr("on")},
			want:     "--flash-attn on",
			option:   CreationOption{Name: "flash_attn", Value: "on"},
		},
		{
			name:     "cache_type_k",
			settings: CommandSettings{CacheTypeK: strPtr("q8_0")},
			want:     "--cache-type-k q8_0",
			option:   CreationOption{Name: "cache_type_k", Value: "q8_0"},
		},
		{
			name:     "cache_type_v",
			settings: CommandSettings{CacheTypeV: strPtr("q4_1")},
			want:     "--cache-type-v q4_1",
			option:   CreationOption{Name: "cache_type_v", Value: "q4_1"},
		},
		{
			name:     "gpu_offload auto symbol preserved",
			settings: CommandSettings{GPUOffload: strPtr("auto")},
			want:     "--gpu-layers auto",
			option:   CreationOption{Name: "gpu_layers", Value: "auto"},
		},
		{
			name:     "gpu_offload all symbol preserved",
			settings: CommandSettings{GPUOffload: strPtr("all")},
			want:     "--gpu-layers all",
			option:   CreationOption{Name: "gpu_layers", Value: "all"},
		},
		{
			name:     "gpu_offload integer string",
			settings: CommandSettings{GPUOffload: strPtr("24")},
			want:     "--gpu-layers 24",
			option:   CreationOption{Name: "gpu_layers", Value: "24"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := CreationCommandInput{
				ModelPath:  "/models/new.gguf",
				Executable: "llama-server",
				Settings:   tt.settings,
			}
			got, err := BuildCreationCommand(input)
			if err != nil {
				t.Fatal(err)
			}
			want := "llama-server --port ${PORT} --model '/models/new.gguf' " + tt.want
			if got.command != want {
				t.Fatalf("command = %q; want %q", got.command, want)
			}
			if len(got.Options) != 2 || got.Options[1] != tt.option {
				t.Fatalf("options = %#v; want port plus %#v", got.Options, tt.option)
			}
			// A generated explicit command must be reusable as a template so
			// downstream preview/proposal validation stays consistent.
			if _, err := BuildCreationCommand(CreationCommandInput{
				ModelPath: "/models/new.gguf", TemplateCommand: got.command,
			}); err != nil {
				t.Fatalf("generated command rejected as template: %v", err)
			}
		})
	}
}

// TestCreationTypedSettingsRejectsOutOfPolicyValues asserts explicit settings
// outside catalog policy fail closed, without leaking values in errors.
func TestCreationTypedSettingsRejectsOutOfPolicyValues(t *testing.T) {
	int32Ptr := func(v int32) *int32 { return &v }
	strPtr := func(v string) *string { return &v }
	tests := []struct {
		name     string
		settings CommandSettings
	}{
		{"batch below minimum", CommandSettings{Batch: int32Ptr(0)}},
		{"batch above maximum", CommandSettings{Batch: int32Ptr(4097)}},
		{"batch negative", CommandSettings{Batch: int32Ptr(-1)}},
		{"ubatch zero", CommandSettings{Ubatch: int32Ptr(0)}},
		{"parallel zero", CommandSettings{Parallel: int32Ptr(0)}},
		{"parallel below auto", CommandSettings{Parallel: int32Ptr(-2)}},
		{"flash_attn uppercase", CommandSettings{FlashAttn: strPtr("AUTO")}},
		{"flash_attn unknown", CommandSettings{FlashAttn: strPtr("maybe")}},
		{"cache type unsupported", CommandSettings{CacheTypeK: strPtr("f8_0")}},
		{"cache type uppercase", CommandSettings{CacheTypeV: strPtr("Q8_0")}},
		{"gpu_offload below -1", CommandSettings{GPUOffload: strPtr("-2")}},
		{"gpu_offload non-integer", CommandSettings{GPUOffload: strPtr("ALL")}},
		{"gpu_offload empty", CommandSettings{GPUOffload: strPtr("")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := BuildCreationCommand(CreationCommandInput{
				ModelPath:  "/models/new.gguf",
				Executable: "llama-server",
				Settings:   tt.settings,
			})
			if err == nil {
				t.Fatalf("out-of-policy setting accepted: %q", got.command)
			}
			if got.command != "" || len(got.Options) != 0 {
				t.Fatalf("failed build leaked partial command: %#v", got)
			}
		})
	}
}

// TestCreationTypedSettingsRejectsGPULayersAndGPUOffloadConflict asserts the
// legacy integer GPULayers field and the typed string GPUOffload are mutually
// exclusive: either ordering of the two fields is rejected.
func TestCreationTypedSettingsRejectsGPULayersAndGPUOffloadConflict(t *testing.T) {
	layers := int32(8)
	offload := "auto"
	tests := []CreationCommandInput{
		{
			ModelPath:  "/models/new.gguf",
			Executable: "llama-server",
			GPULayers:  &layers,
			Settings:   CommandSettings{GPUOffload: &offload},
		},
		{
			ModelPath:  "/models/new.gguf",
			Executable: "llama-server",
			Settings:   CommandSettings{GPUOffload: &offload},
			GPULayers:  &layers,
		},
	}
	for i, input := range tests {
		got, err := BuildCreationCommand(input)
		if err == nil {
			t.Fatalf("case %d: conflicting offload settings accepted: %q", i, got.command)
		}
		if got.command != "" || len(got.Options) != 0 {
			t.Fatalf("case %d: conflict leaked partial command: %#v", i, got)
		}
	}
}

// TestCreationTypedSettingsRejectsExplicitSettingsWithTemplate asserts each
// new typed setting counts as an explicit setting so it cannot ride along with
// a template command (hasCreationSettings lockstep).
func TestCreationTypedSettingsRejectsExplicitSettingsWithTemplate(t *testing.T) {
	int32Ptr := func(v int32) *int32 { return &v }
	strPtr := func(v string) *string { return &v }
	template := "llama-server --port ${PORT} -m '/models/old.gguf'"
	tests := []struct {
		name     string
		settings CommandSettings
		extra    func(*CreationCommandInput)
	}{
		{"batch", CommandSettings{Batch: int32Ptr(512)}, nil},
		{"ubatch", CommandSettings{Ubatch: int32Ptr(256)}, nil},
		{"parallel", CommandSettings{Parallel: int32Ptr(-1)}, nil},
		{"flash_attn", CommandSettings{FlashAttn: strPtr("auto")}, nil},
		{"cache_type_k", CommandSettings{CacheTypeK: strPtr("f16")}, nil},
		{"gpu_offload", CommandSettings{GPUOffload: strPtr("all")}, nil},
		{"gpu_layers", CommandSettings{}, func(input *CreationCommandInput) { input.GPULayers = int32Ptr(4) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := CreationCommandInput{
				ModelPath:       "/models/new.gguf",
				TemplateCommand: template,
				Settings:        tt.settings,
			}
			if tt.extra != nil {
				tt.extra(&input)
			}
			if _, err := BuildCreationCommand(input); err == nil {
				t.Fatalf("template combined with explicit %s accepted", tt.name)
			}
		})
	}
}

// TestCreationTypedSettingsNoSymbolCoercion confirms symbols and exact values
// are never rewritten, including an integer-shaped GPUOffload string alongside
// a legacy GPULayers pointer that is only legal when GPUOffload is absent.
func TestCreationTypedSettingsNoSymbolCoercion(t *testing.T) {
	int32Ptr := func(v int32) *int32 { return &v }
	strPtr := func(v string) *string { return &v }
	got, err := BuildCreationCommand(CreationCommandInput{
		ModelPath: "/models/new.gguf", Executable: "llama-server",
		Settings: CommandSettings{Batch: int32Ptr(2048), GPUOffload: strPtr("auto")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.command, "--batch-size 2048 --gpu-layers auto") {
		t.Fatalf("command lost exact values: %q", got.command)
	}
	for _, option := range got.Options {
		switch option.Name {
		case "batch":
			if option.Value != "2048" {
				t.Fatalf("batch value coerced: %#v", option)
			}
		case "gpu_layers":
			if option.Value != "auto" {
				t.Fatalf("offload symbol coerced: %#v", option)
			}
		}
	}
	// Legacy integer form remains available when GPUOffload is absent.
	layers := int32(-1)
	got, err = BuildCreationCommand(CreationCommandInput{
		ModelPath: "/models/new.gguf", Executable: "llama-server", GPULayers: &layers,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.command, "--gpu-layers -1") {
		t.Fatalf("legacy gpu-layers -1 lost: %q", got.command)
	}
}
