package modelconfig

import (
	"strings"
	"testing"
)

func TestRewriteCommandGPULayersAliases(t *testing.T) {
	for _, command := range []string{
		"llama-server -ngl 24",
		"llama-server --gpu-layers 24",
		"llama-server --n-gpu-layers 24",
	} {
		auto := "auto"
		got, err := RewriteCommand(command, CommandSettings{GPUOffload: &auto})
		if err != nil || got != strings.SplitN(command, "24", 2)[0]+"auto" {
			t.Fatalf("alias edit %q: got %q, %v", command, got, err)
		}
		all := "all"
		got, err = RewriteCommand(command, CommandSettings{GPUOffload: &all})
		if err != nil || !strings.HasSuffix(got, "all") {
			t.Fatalf("alias edit to all %q: got %q, %v", command, got, err)
		}
	}
}

func TestRewriteCommandGPUOffloadSymbolsAreNotCoerced(t *testing.T) {
	for _, value := range []string{"auto", "all"} {
		v := value
		got, err := RewriteCommand("llama-server -ngl 24", CommandSettings{GPUOffload: &v})
		if err != nil || got != "llama-server -ngl "+value {
			t.Fatalf("symbol %q edit: got %q, %v", value, got, err)
		}
		if strings.Contains(got, "-1") || strings.Contains(got, "-2") {
			t.Fatalf("symbol %q was coerced to an integer: %q", value, got)
		}
	}
}

func TestRewriteCommandGPUOffloadIntegerValues(t *testing.T) {
	for _, value := range []string{"-1", "0", "1", "24", "80"} {
		v := value
		got, err := RewriteCommand("llama-server -ngl 24", CommandSettings{GPUOffload: &v})
		if err != nil || got != "llama-server -ngl "+value {
			t.Fatalf("integer %q rejected: %q, %v", value, got, err)
		}
	}
	for _, value := range []string{"-2", "-100", "24x", "", "AUTO", "All", "99999999999"} {
		v := value
		if _, err := RewriteCommand("llama-server -ngl 24", CommandSettings{GPUOffload: &v}); err == nil {
			t.Fatalf("accepted invalid GPU offload value %q", value)
		}
	}
}

func TestReadSettingsDocumentReadsGPUOffload(t *testing.T) {
	for _, command := range []string{
		"llama-server -ngl auto",
		"llama-server --gpu-layers all",
		"llama-server --n-gpu-layers 24",
	} {
		snapshot, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: '"+command+"'}}"))
		if err != nil || snapshot.Settings.GPUOffload == nil {
			t.Fatalf("%q not read back: %+v, %v", command, snapshot.Settings, err)
		}
	}
	value := "24"
	snapshot, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: 'llama-server -ngl 24'}}"))
	if err != nil || snapshot.Settings.GPUOffload == nil || *snapshot.Settings.GPUOffload != value {
		t.Fatalf("integer readback mismatch: %+v, %v", snapshot.Settings, err)
	}
	absent, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: 'llama-server --host 0.0.0.0'}}"))
	if err != nil || absent.Settings.GPUOffload != nil {
		t.Fatalf("absent GPU offload inferred: %+v, %v", absent.Settings, err)
	}
}

func TestReadSettingsDocumentRejectsInvalidExistingGPUOffload(t *testing.T) {
	for _, command := range []string{
		"llama-server -ngl abc",
		"llama-server -ngl 24x",
		"llama-server --gpu-layers AUTO",
	} {
		t.Run(command, func(t *testing.T) {
			if _, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: '"+command+"'}}")); err == nil {
				t.Fatal("accepted invalid existing GPU offload value")
			}
		})
	}
}

func TestPreviewDocumentGPULayersMacroSourceIsNotEditable(t *testing.T) {
	input := "macros:\n" +
		"  base: llama-server --host 0.0.0.0 --port ${PORT}\n" +
		"  shared_ngl: '24'\n" +
		"models:\n" +
		"  model:\n" +
		"    cmd: >-\n" +
		"      ${base} -ngl ${shared_ngl}\n"
	value := "auto"
	if _, err := PreviewDocument("local", "model", []byte(input), CommandSettings{GPUOffload: &value}); err == nil ||
		!strings.Contains(err.Error(), "shared macro") {
		t.Fatalf("macro-derived GPU offload value was mutable per model: %v", err)
	}
	snapshot, err := ReadSettingsDocument("local", "model", []byte(input))
	if err != nil || snapshot.Settings.GPUOffload == nil || *snapshot.Settings.GPUOffload != "24" {
		t.Fatalf("macro GPU offload setting not read: %+v, %v", snapshot.Settings, err)
	}
}

func TestPreviewDocumentGPULayersEnvOverrideRejected(t *testing.T) {
	input := "models: {\n  model: {\n    env: ['LLAMA_ARG_N_GPU_LAYERS=secret-value'],\n" +
		"    cmd: 'llama-server -ngl 24 --port 8080',\n  },\n}\n"
	value := "auto"
	_, err := PreviewDocument("local", "model", []byte(input), CommandSettings{GPUOffload: &value})
	if err == nil {
		t.Fatal("accepted edit shadowed by LLAMA_ARG_N_GPU_LAYERS override")
	}
	if strings.Contains(err.Error(), "secret-value") || strings.Contains(err.Error(), "LLAMA_ARG_N_GPU_LAYERS") {
		t.Fatalf("error leaked env value or name: %v", err)
	}
}

func TestPreviewDocumentGPULayersRoundTripPreservesUnrelatedBytes(t *testing.T) {
	input := []byte("models: {model: {cmd: 'llama-server -ngl 24 -c 8192 --host 0.0.0.0'}}\n")
	value := "all"
	preview := previewDocument(t, "model", input, CommandSettings{GPUOffload: &value})
	want := strings.Replace(string(input), "-ngl 24", "-ngl all", 1)
	if string(preview.candidate) != want {
		t.Fatalf("unexpected candidate: %q", preview.candidate)
	}
	if len(preview.Changes) != 1 || preview.Changes[0] != (SettingChange{Setting: "gpu_layers", Before: "24", After: "all"}) {
		t.Fatalf("unexpected changes: %#v", preview.Changes)
	}
}
