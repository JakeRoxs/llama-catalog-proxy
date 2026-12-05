package modelconfig

import (
	"strings"
	"testing"
)

func TestRewriteCommandFlashAttnAndCacheTypeValues(t *testing.T) {
	flash := []string{"on", "off", "auto"}
	cacheTypes := []string{"f32", "f16", "bf16", "q8_0", "q4_0", "q4_1", "iq4_nl", "q5_0", "q5_1"}
	command := "llama-server --flash-attn on --cache-type-k f32 --cache-type-v f16 --host 0.0.0.0"
	settings := CommandSettings{
		FlashAttn:  &[]string{"auto"}[0],
		CacheTypeK: &[]string{"q4_0"}[0],
		CacheTypeV: &[]string{"q8_0"}[0],
	}
	got, err := RewriteCommand(command, settings)
	if err != nil {
		t.Fatal(err)
	}
	want := "llama-server --flash-attn auto --cache-type-k q4_0 --cache-type-v q8_0 --host 0.0.0.0"
	if got != want {
		t.Fatalf("unexpected edited command: %q", got)
	}
	for _, value := range flash {
		v := value
		if _, err := RewriteCommand(command, CommandSettings{FlashAttn: &v}); err != nil {
			t.Fatalf("flash_attn %q rejected: %v", value, err)
		}
	}
	for _, name := range []string{"CacheTypeK", "CacheTypeV"} {
		for _, value := range cacheTypes {
			v := value
			settings := CommandSettings{}
			if name == "CacheTypeK" {
				settings.CacheTypeK = &v
			} else {
				settings.CacheTypeV = &v
			}
			flag := "--cache-type-k"
			if name == "CacheTypeV" {
				flag = "--cache-type-v"
			}
			if _, err := RewriteCommand("llama-server "+flag+" f32", settings); err != nil {
				t.Fatalf("%s %q rejected: %v", name, value, err)
			}
		}
	}
}

func TestRewriteCommandRejectsInvalidEnumValues(t *testing.T) {
	invalid := []struct {
		name     string
		settings CommandSettings
	}{
		{"flash attn uppercase", CommandSettings{FlashAttn: strPtr("ON")}},
		{"flash attn unknown", CommandSettings{FlashAttn: strPtr("enabled")}},
		{"flash attn empty", CommandSettings{FlashAttn: strPtr("")}},
		{"cache type k uppercase", CommandSettings{CacheTypeK: strPtr("Q4_0")}},
		{"cache type k unknown", CommandSettings{CacheTypeK: strPtr("q4_2")}},
		{"cache type v numeric", CommandSettings{CacheTypeV: strPtr("4")}},
		{"cache type v empty", CommandSettings{CacheTypeV: strPtr("")}},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := RewriteCommand("llama-server --flash-attn on --cache-type-k f32 --cache-type-v f16", tt.settings); err == nil {
				t.Fatal("accepted invalid enum value")
			}
		})
	}
}

func TestReadSettingsDocumentReadsEnumSettings(t *testing.T) {
	value := "q5_1"
	input := []byte("models: {example: {cmd: 'llama-server --flash-attn auto --cache-type-k " + value + " --cache-type-v f32'}}")
	snapshot, err := ReadSettingsDocument("local", "example", input)
	if err != nil || snapshot.Settings.FlashAttn == nil || *snapshot.Settings.FlashAttn != "auto" ||
		snapshot.Settings.CacheTypeK == nil || *snapshot.Settings.CacheTypeK != value ||
		snapshot.Settings.CacheTypeV == nil || *snapshot.Settings.CacheTypeV != "f32" {
		t.Fatalf("enum settings not read back: %+v, %v", snapshot.Settings, err)
	}
	absent, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: 'llama-server --host 0.0.0.0'}}"))
	if err != nil || absent.Settings.FlashAttn != nil || absent.Settings.CacheTypeK != nil || absent.Settings.CacheTypeV != nil {
		t.Fatalf("absent enum values must not be inferred: %+v, %v", absent.Settings, err)
	}
}

func TestReadSettingsDocumentRejectsInvalidExistingEnumValues(t *testing.T) {
	for _, command := range []string{
		"llama-server --flash-attn ON",
		"llama-server --flash-attn maybe",
		"llama-server --cache-type-k q4_2",
		"llama-server --cache-type-v F16",
	} {
		t.Run(command, func(t *testing.T) {
			if _, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: '"+command+"'}}")); err == nil {
				t.Fatal("accepted invalid existing enum value")
			}
		})
	}
}

func TestPreviewDocumentEnumMacroSourceIsNotEditable(t *testing.T) {
	input := "macros:\n" +
		"  base: llama-server --host 0.0.0.0 --port ${PORT}\n" +
		"  shared_attn: 'on'\n" +
		"  shared_k: q4_0\n" +
		"models:\n" +
		"  model:\n" +
		"    cmd: >-\n" +
		"      ${base} --flash-attn ${shared_attn} --cache-type-k ${shared_k}\n"
	flash := "auto"
	cacheType := "f16"
	settings := CommandSettings{FlashAttn: &flash, CacheTypeK: &cacheType}
	if _, err := PreviewDocument("local", "model", []byte(input), settings); err == nil ||
		!strings.Contains(err.Error(), "shared macro") {
		t.Fatalf("macro-derived enum value was mutable per model: %v", err)
	}
	snapshot, err := ReadSettingsDocument("local", "model", []byte(input))
	if err != nil || snapshot.Settings.FlashAttn == nil || *snapshot.Settings.FlashAttn != "on" ||
		snapshot.Settings.CacheTypeK == nil || *snapshot.Settings.CacheTypeK != "q4_0" {
		t.Fatalf("macro enum settings not read: %+v, %v", snapshot.Settings, err)
	}
}

func TestPreviewDocumentEnumRoundTripPreservesUnrelatedBytes(t *testing.T) {
	input := []byte("secret: confidential\nmodels:\n  model:\n    env: [\"TOKEN=confidential\"]\n    cmd: 'llama-server --flash-attn on -c 8192 --cache-type-v f32'\n")
	flash := "off"
	cacheType := "q4_1"
	preview := previewDocument(t, "model", input, CommandSettings{FlashAttn: &flash, CacheTypeV: &cacheType})
	want := strings.Replace(string(input), "--flash-attn on -c 8192 --cache-type-v f32", "--flash-attn off -c 8192 --cache-type-v q4_1", 1)
	if string(preview.candidate) != want {
		t.Fatalf("unrelated bytes changed: %q", preview.candidate)
	}
	if len(preview.Changes) != 2 ||
		preview.Changes[0] != (SettingChange{Setting: "flash_attn", Before: "on", After: "off"}) ||
		preview.Changes[1] != (SettingChange{Setting: "cache_type_v", Before: "f32", After: "q4_1"}) {
		t.Fatalf("unexpected changes: %#v", preview.Changes)
	}
	assertNoSecretLeak(t, "preview", preview, "confidential", "TOKEN=")
}

func strPtr(value string) *string { return &value }
