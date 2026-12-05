package modelconfig

import (
	"strings"
	"testing"
)

// envConflictCases pairs each currently wired typed setting with an existing
// command form and the exact per-model LLAMA_ARG_* override that must reject
// the edit. Names are verified against llama.cpp common/arg.cpp set_env calls.
var envConflictCases = []struct {
	setting string
	cmd     string
	apply   func(CommandSettings, *testing.T) CommandSettings
}{
	{"context", "-c 8192", func(s CommandSettings, t *testing.T) CommandSettings {
		v := int32(4096)
		s.ContextSize = &v
		return s
	}},
	{"fit", "--fit on", func(s CommandSettings, t *testing.T) CommandSettings {
		v := false
		s.Fit = &v
		return s
	}},
	{"fit_context", "--fit-ctx 8192", func(s CommandSettings, t *testing.T) CommandSettings {
		v := int32(4096)
		s.FitContext = &v
		return s
	}},
	{"fit_target", "--fit-target 120", func(s CommandSettings, t *testing.T) CommandSettings {
		v := int32(64)
		s.FitTarget = &v
		return s
	}},
	{"cache_ram", "--cache-ram 1024", func(s CommandSettings, t *testing.T) CommandSettings {
		v := int32(-1)
		s.CacheRAM = &v
		return s
	}},
	{"batch", "-b 512", func(s CommandSettings, t *testing.T) CommandSettings {
		v := int32(1024)
		s.Batch = &v
		return s
	}},
	{"ubatch", "-ub 256", func(s CommandSettings, t *testing.T) CommandSettings {
		v := int32(512)
		s.Ubatch = &v
		return s
	}},
	{"parallel", "--parallel 4", func(s CommandSettings, t *testing.T) CommandSettings {
		v := int32(-1)
		s.Parallel = &v
		return s
	}},
	{"flash_attn", "--flash-attn on", func(s CommandSettings, t *testing.T) CommandSettings {
		v := "off"
		s.FlashAttn = &v
		return s
	}},
	{"cache_type_k", "--cache-type-k f16", func(s CommandSettings, t *testing.T) CommandSettings {
		v := "q8_0"
		s.CacheTypeK = &v
		return s
	}},
	{"cache_type_v", "--cache-type-v f16", func(s CommandSettings, t *testing.T) CommandSettings {
		v := "bf16"
		s.CacheTypeV = &v
		return s
	}},
	{"gpu_layers", "-ngl 24", func(s CommandSettings, t *testing.T) CommandSettings {
		v := "auto"
		s.GPUOffload = &v
		return s
	}},
}

func TestPreviewDocumentRejectsPerModelEnvOverride(t *testing.T) {
	for _, testCase := range envConflictCases {
		t.Run(testCase.setting, func(t *testing.T) {
			name, ok := settingEnvNames[testCase.setting]
			if !ok {
				t.Fatalf("setting %q has no mapped environment name", testCase.setting)
			}
			input := "models: {\n  model: {\n    env: ['" + name + "=secret-value'],\n" +
				"    cmd: 'llama-server " + testCase.cmd + " --port 8080',\n  },\n}\n"
			settings := testCase.apply(CommandSettings{}, t)
			_, err := PreviewDocument("local", "model", []byte(input), settings)
			if err == nil {
				t.Fatal("accepted edit shadowed by per-model env override")
			}
			if strings.Contains(err.Error(), "secret-value") || strings.Contains(err.Error(), name) {
				t.Fatalf("error leaked env value or name: %v", err)
			}
		})
	}
}

func TestPreviewDocumentEnvOverrideRejectedRegardlessOfValue(t *testing.T) {
	ctx := int32(4096)
	for _, entry := range []string{
		"'LLAMA_ARG_CTX_SIZE=secret'",
		"'LLAMA_ARG_CTX_SIZE='",
		"LLAMA_ARG_CTX_SIZE",
	} {
		input := "models: {model: {env: [" + entry + "], cmd: 'llama-server -c 8192'}}\n"
		if _, err := PreviewDocument("local", "model", []byte(input), CommandSettings{ContextSize: &ctx}); err == nil {
			t.Fatalf("accepted env entry %q shadowing a typed setting", entry)
		}
	}
}

func TestPreviewDocumentUnrelatedEnvDoesNotBlockOtherEdits(t *testing.T) {
	input := "models: {\n  model: {\n    env: ['TOKEN=secret-value', 'OTHER=1'],\n" +
		"    cmd: 'llama-server -c 8192 --port 8080',\n  },\n}\n"
	ctx := int32(4096)
	preview := previewDocument(t, "model", []byte(input), CommandSettings{ContextSize: &ctx})
	if len(preview.Changes) != 1 || preview.Changes[0].Setting != "context" {
		t.Fatalf("unexpected changes: %#v", preview.Changes)
	}
	if !strings.Contains(string(preview.candidate), "'TOKEN=secret-value', 'OTHER=1'") {
		t.Fatalf("unrelated env entries were altered:\n%s", preview.candidate)
	}
}

func TestPreviewDocumentEnvMappingOnlyAffectsMatchingSetting(t *testing.T) {
	// An override for batch must not block editing a different setting.
	input := "models: {model: {env: ['LLAMA_ARG_BATCH=secret'], cmd: 'llama-server -c 8192 --port 8080'}}\n"
	ctx := int32(4096)
	preview := previewDocument(t, "model", []byte(input), CommandSettings{ContextSize: &ctx})
	if !strings.Contains(string(preview.candidate), "-c 4096") {
		t.Fatalf("non-conflicting edit blocked:\n%s", preview.candidate)
	}
	// Editing batch itself with the same override present must be rejected.
	batch := int32(1024)
	input = "models: {model: {env: ['LLAMA_ARG_BATCH=secret'], cmd: 'llama-server -b 512'}}\n"
	if _, err := PreviewDocument("local", "model", []byte(input), CommandSettings{Batch: &batch}); err == nil {
		t.Fatal("accepted batch edit shadowed by LLAMA_ARG_BATCH override")
	}
}

func TestPreviewDocumentFailsClosedOnUnsupportedEnvShape(t *testing.T) {
	ctx := int32(4096)
	for name, env := range map[string]string{
		"mapping":     "{LLAMA_ARG_CTX_SIZE: secret}",
		"alias":       "&shared ['LLAMA_ARG_CTX_SIZE=1']",
		"nested list": "[['LLAMA_ARG_CTX_SIZE=1']]",
		"number":      "[42]",
	} {
		t.Run(name, func(t *testing.T) {
			input := "models: {model: {env: " + env + ", cmd: 'llama-server -c 8192'}}\n"
			_, err := PreviewDocument("local", "model", []byte(input), CommandSettings{ContextSize: &ctx})
			if err == nil {
				t.Fatal("accepted unsupported env representation")
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("error leaked env content: %v", err)
			}
		})
	}
}

func TestPreviewDocumentEmptyOrNullEnvIsHandled(t *testing.T) {
	ctx := int32(4096)
	for _, env := range []string{"", " env: null,"} {
		input := "models: {model: {" + env + " cmd: 'llama-server -c 8192'}}\n"
		preview, err := PreviewDocument("local", "model", []byte(input), CommandSettings{ContextSize: &ctx})
		if err != nil {
			t.Fatalf("env %q rejected: %v", env, err)
		}
		if !strings.Contains(string(preview.candidate), "-c 4096") {
			t.Fatalf("edit not applied:\n%s", preview.candidate)
		}
	}
}

func TestPreviewDocumentWithoutEnvKeepsCurrentBehavior(t *testing.T) {
	input := []byte("models: {model: {cmd: 'llama-server -c 8192 --port 8080'}}\n")
	ctx := int32(4096)
	preview := previewDocument(t, "model", input, CommandSettings{ContextSize: &ctx})
	want := strings.Replace(string(input), "-c 8192", "-c 4096", 1)
	if string(preview.candidate) != want {
		t.Fatalf("unexpected candidate: %q", preview.candidate)
	}
}

func TestSettingEnvNamesCoverWiredTypedSettings(t *testing.T) {
	wired := map[string]bool{}
	for _, testCase := range envConflictCases {
		wired[testCase.setting] = true
	}
	for setting := range settingEnvNames {
		if !wired[setting] {
			t.Fatalf("mapped env name for setting %q is not wired for editing", setting)
		}
	}
	for setting := range wired {
		if _, ok := settingEnvNames[setting]; !ok {
			t.Fatalf("wired setting %q has no env mapping", setting)
		}
	}
}
