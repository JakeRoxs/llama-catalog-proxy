package modelconfig

import (
	"strings"
	"testing"
)

// The short aliases exercised here are registered upstream in
// llama.cpp common/arg.cpp (read-only reference):
//
//	-np  -> --parallel      arg.cpp:2534 (server) and arg.cpp:2545 (non-server)
//	-fa  -> --flash-attn    arg.cpp:1744
//	-ctk -> --cache-type-k  arg.cpp:2427
//	-ctv -> --cache-type-v  arg.cpp:2440
//
// Each alias maps to the same canonical typed setting as its long form, so
// validation, read-back, and duplicate detection are shared.

func TestShortAliasMapMatchesUpstreamEvidence(t *testing.T) {
	aliases := map[string]string{
		"-np":  "parallel",     // arg.cpp:2534, arg.cpp:2545
		"-fa":  "flash_attn",   // arg.cpp:1744
		"-ctk": "cache_type_k", // arg.cpp:2427
		"-ctv": "cache_type_v", // arg.cpp:2440
	}
	for alias, canonical := range aliases {
		option, ok := commandOptions[alias]
		if !ok || option.name != canonical || !option.hasValue {
			t.Fatalf("alias %q does not map to value-taking canonical %q: %+v, %v", alias, canonical, option, ok)
		}
	}
}

func TestRewriteCommandRecognizesShortAliases(t *testing.T) {
	tests := []struct {
		name     string
		command  string
		settings CommandSettings
		want     string
	}{
		{
			"parallel short alias slot count", "llama-server -np 4 --host 0.0.0.0",
			CommandSettings{Parallel: int32Ptr(2)},
			"llama-server -np 2 --host 0.0.0.0",
		},
		{
			"parallel short alias auto", "llama-server -np 4",
			CommandSettings{Parallel: int32Ptr(-1)},
			"llama-server -np -1",
		},
		{
			"flash attn short alias", "llama-server -fa on -c 8192",
			CommandSettings{FlashAttn: strPtr("off")},
			"llama-server -fa off -c 8192",
		},
		{
			"cache type k short alias", "llama-server -ctk f32 -c 8192",
			CommandSettings{CacheTypeK: strPtr("q4_0")},
			"llama-server -ctk q4_0 -c 8192",
		},
		{
			"cache type v short alias", "llama-server -ctv f32 -c 8192",
			CommandSettings{CacheTypeV: strPtr("q8_0")},
			"llama-server -ctv q8_0 -c 8192",
		},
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

func TestRewriteCommandShortAliasEditsReportCanonicalSetting(t *testing.T) {
	_, changes, err := rewriteCommand("llama-server -np 4 -fa on -ctk f32", CommandSettings{
		Parallel:   int32Ptr(8),
		FlashAttn:  strPtr("auto"),
		CacheTypeK: strPtr("q4_1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []SettingChange{
		{Setting: "parallel", Before: "4", After: "8"},
		{Setting: "flash_attn", Before: "on", After: "auto"},
		{Setting: "cache_type_k", Before: "f32", After: "q4_1"},
	}
	if len(changes) != len(want) {
		t.Fatalf("changes = %#v, want %#v", changes, want)
	}
	for i := range want {
		if changes[i] != want[i] {
			t.Fatalf("change %d = %#v, want %#v", i, changes[i], want[i])
		}
	}
}

func TestReadSettingsDocumentReadsShortAliases(t *testing.T) {
	tests := []struct {
		command string
		check   func(CommandSettings) bool
	}{
		{"llama-server -np 4", func(s CommandSettings) bool { return s.Parallel != nil && *s.Parallel == 4 }},
		{"llama-server -np -1", func(s CommandSettings) bool { return s.Parallel != nil && *s.Parallel == -1 }},
		{"llama-server -fa auto", func(s CommandSettings) bool { return s.FlashAttn != nil && *s.FlashAttn == "auto" }},
		{"llama-server -ctk q5_1", func(s CommandSettings) bool { return s.CacheTypeK != nil && *s.CacheTypeK == "q5_1" }},
		{"llama-server -ctv f32", func(s CommandSettings) bool { return s.CacheTypeV != nil && *s.CacheTypeV == "f32" }},
	}
	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			snapshot, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: '"+tt.command+"'}}"))
			if err != nil || !tt.check(snapshot.Settings) {
				t.Fatalf("%q not read back into canonical field: %+v, %v", tt.command, snapshot.Settings, err)
			}
		})
	}
	absent, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: 'llama-server --host 0.0.0.0'}}"))
	if err != nil || absent.Settings.Parallel != nil || absent.Settings.FlashAttn != nil ||
		absent.Settings.CacheTypeK != nil || absent.Settings.CacheTypeV != nil {
		t.Fatalf("absent alias settings must not be inferred: %+v, %v", absent.Settings, err)
	}
}

func TestReadSettingsDocumentRejectsInvalidShortAliasValues(t *testing.T) {
	for _, command := range []string{
		"llama-server -np 0",
		"llama-server -np -2",
		"llama-server -np abc",
		"llama-server -fa ON",
		"llama-server -fa maybe",
		"llama-server -ctk q4_2",
		"llama-server -ctv F32",
	} {
		t.Run(command, func(t *testing.T) {
			if _, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: '"+command+"'}}")); err == nil {
				t.Fatal("accepted invalid existing short-alias value")
			}
		})
	}
}

func TestRewriteCommandRejectsInvalidShortAliasEdits(t *testing.T) {
	tests := []struct {
		name     string
		command  string
		settings CommandSettings
	}{
		{"parallel zero existing", "llama-server -np 0", CommandSettings{Parallel: int32Ptr(2)}},
		{"parallel auto with invalid existing", "llama-server -np 0", CommandSettings{Parallel: int32Ptr(-1)}},
		{"parallel invalid edit", "llama-server -np 4", CommandSettings{Parallel: int32Ptr(0)}},
		{"parallel invalid edit below", "llama-server -np 4", CommandSettings{Parallel: int32Ptr(-2)}},
		{"flash attn invalid existing", "llama-server -fa ON", CommandSettings{FlashAttn: strPtr("off")}},
		{"flash attn invalid edit", "llama-server -fa on", CommandSettings{FlashAttn: strPtr("maybe")}},
		{"cache type k invalid existing", "llama-server -ctk q4_2", CommandSettings{CacheTypeK: strPtr("f32")}},
		{"cache type v invalid edit", "llama-server -ctv f32", CommandSettings{CacheTypeV: strPtr("")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := RewriteCommand(tt.command, tt.settings); err == nil {
				t.Fatal("accepted invalid short-alias value")
			}
		})
	}
}

func TestRewriteCommandRejectsShortAndLongAliasDuplicates(t *testing.T) {
	for _, command := range []string{
		"llama-server -np 4 --parallel 8",
		"llama-server --parallel 8 -np 4",
		"llama-server -fa on --flash-attn off",
		"llama-server --flash-attn off -fa on",
		"llama-server -ctk f32 --cache-type-k q4_0",
		"llama-server --cache-type-k q4_0 -ctk f32",
		"llama-server -ctv f32 --cache-type-v q8_0",
		"llama-server --cache-type-v q8_0 -ctv f32",
	} {
		t.Run(command, func(t *testing.T) {
			value := int32(2)
			if _, err := RewriteCommand(command, CommandSettings{Parallel: &value, FlashAttn: strPtr("on"), CacheTypeK: strPtr("f32"), CacheTypeV: strPtr("f32")}); err == nil {
				t.Fatal("accepted duplicate short+long alias forms for one setting")
			}
		})
	}
}

func TestUnknownOptionBeforeShortAliasFailsClosed(t *testing.T) {
	ctx := int32(8192)
	if _, err := RewriteCommand("llama-server --other -np 4", CommandSettings{ContextSize: &ctx}); err == nil {
		t.Fatal("unknown option swallowed a now-recognized short alias value")
	}
}

func TestPreviewShortAliasRoundTripPreservesUnrelatedBytes(t *testing.T) {
	input := []byte("secret: confidential\nmodels:\n  model:\n    env: [\"TOKEN=confidential\"]\n    cmd: 'llama-server -np 4 -fa on -ctk f32 -ctv f32'\n")
	preview := previewDocument(t, "model", input, CommandSettings{
		Parallel: int32Ptr(2),
	})
	want := strings.Replace(string(input), "-np 4", "-np 2", 1)
	if string(preview.candidate) != want {
		t.Fatalf("unrelated bytes changed: %q", preview.candidate)
	}
	if len(preview.Changes) != 1 || preview.Changes[0] != (SettingChange{Setting: "parallel", Before: "4", After: "2"}) {
		t.Fatalf("unexpected changes: %#v", preview.Changes)
	}
	assertNoSecretLeak(t, "preview", preview, "confidential", "TOKEN=")
}

func TestPreviewShortAliasMacroValueIsNotEditable(t *testing.T) {
	input := "macros:\n" +
		"  base: llama-server --host 0.0.0.0 --port ${PORT}\n" +
		"  shared_np: \"4\"\n" +
		"models:\n" +
		"  model:\n" +
		"    cmd: >-\n" +
		"      ${base} -np ${shared_np}\n"
	parallel := int32(2)
	if _, err := PreviewDocument("local", "model", []byte(input), CommandSettings{Parallel: &parallel}); err == nil ||
		!strings.Contains(err.Error(), "shared macro") {
		t.Fatalf("macro-derived short-alias value was mutable per model: %v", err)
	}
	snapshot, err := ReadSettingsDocument("local", "model", []byte(input))
	if err != nil || snapshot.Settings.Parallel == nil || *snapshot.Settings.Parallel != 4 {
		t.Fatalf("macro-expanded parallel not read: %+v, %v", snapshot.Settings, err)
	}
}

func int32Ptr(value int32) *int32 { return &value }
