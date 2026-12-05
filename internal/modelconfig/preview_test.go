package modelconfig

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

// assertNoSecretLeak verifies that the JSON representation of value does not
// contain any of the given secrets (configuration values that must remain
// private in serialized previews and snapshots).
func assertNoSecretLeak(t *testing.T, label string, value interface{}, secrets ...string) {
	t.Helper()
	public, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	text := string(public)
	for _, secret := range secrets {
		if strings.Contains(text, secret) {
			t.Fatalf("%s leaked configuration: %s", label, text)
		}
	}
}

// previewDocument invokes PreviewDocument for the local target and fails the
// test on any error, returning the preview.
func previewDocument(t *testing.T, modelID string, input []byte, settings CommandSettings) Preview {
	t.Helper()
	preview, err := PreviewDocument("local", modelID, input, settings)
	if err != nil {
		t.Fatal(err)
	}
	return preview
}

func assertSourceRevision(t *testing.T, input []byte, got string) {
	t.Helper()
	sum := sha256.Sum256(input)
	want := hex.EncodeToString(sum[:])
	if got != want {
		t.Fatalf("revision = %q, want SHA-256 %q", got, want)
	}
}

func TestPreviewDocumentPreservesAllOtherBytes(t *testing.T) {
	input := `# unrelated token: secret-value
apiKeys: [secret-value]
groups:
  workers: {members: [model-a, model-b]}
models:
  model-a: # owner comment
    aliases: [alias-a]
    env: ["TOKEN=secret-value"]
    cmd: "llama-server -c 8192 --cache-ram 1024 -m /models/a.gguf" # keep this
    metadata: {other: unchanged}
  model-b:
    cmd: other-server
`
	ctx, cache := int32(4096), int32(-1)
	preview := previewDocument(t, "model-a", []byte(input), CommandSettings{ContextSize: &ctx, CacheRAM: &cache})
	expected := strings.Replace(input, "-c 8192 --cache-ram 1024", "-c 4096 --cache-ram -1", 1)
	if string(preview.candidate) != expected {
		t.Fatalf("configuration outside target changed: %q", preview.candidate)
	}
	assertSourceRevision(t, []byte(input), preview.Revision)
	if preview.TargetID != "local" || preview.ModelID != "model-a" ||
		len(preview.Changes) != 2 || preview.Changes[0] != (SettingChange{Setting: "context", Before: "8192", After: "4096"}) ||
		preview.Changes[1] != (SettingChange{Setting: "cache_ram", Before: "1024", After: "-1"}) {
		t.Fatalf("unexpected preview: %#v", preview)
	}
	assertNoSecretLeak(t, "preview", preview, "secret-value", "llama-server", "/models/")
}

func TestReadSettingsDocumentReportsOnlyExplicitTypedSettings(t *testing.T) {
	input := []byte("secret: confidential\nmodels: {example: {cmd: 'llama-server -m /private/model.gguf -c 0 --fit off --fit-ctx 8192 --fit-target 120 --cache-ram -1'}}\n")
	snapshot, err := ReadSettingsDocument("local", "example", input)
	if err != nil {
		t.Fatal(err)
	}
	assertSourceRevision(t, input, snapshot.Revision)
	result, err := json.Marshal(snapshot.Settings)
	if err != nil {
		t.Fatal(err)
	}
	if string(result) != `{"context_size":0,"fit":false,"fit_context":8192,"fit_target":120,"cache_ram":-1}` {
		t.Fatalf("unexpected settings: %s", result)
	}
	assertNoSecretLeak(t, "snapshot", snapshot, "confidential", "/private/", "llama-server")
	empty, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: 'llama-server --port 8080'}}"))
	if err != nil {
		t.Fatal(err)
	}
	result, err = json.Marshal(empty.Settings)
	if err != nil || string(result) != "{}" {
		t.Fatalf("absent values must not be inferred: %s, %v", result, err)
	}
}

func TestReadSettingsDocumentRejectsInvalidSettings(t *testing.T) {
	for _, command := range []string{
		"llama-server -c 4 --fit maybe",
		"llama-server -c 4294967296",
		"llama-server --cache-ram -2",
		"llama-server -c 4 --ctx-size 8",
		"llama-server -c 4 --unknown --ctx-size 5",
	} {
		t.Run(command, func(t *testing.T) {
			_, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: '"+command+"'}}"))
			if err == nil || strings.Contains(err.Error(), "confidential") {
				t.Fatalf("invalid command accepted or leaked: %v", err)
			}
		})
	}
}

func TestPreviewDocumentSupportsPlainAndQuotedScalars(t *testing.T) {
	ctx := int32(32)
	for _, line := range []string{
		"    cmd: llama-server -c 16 # comment\n",
		"    cmd: 'llama-server -c 16' # comment\n",
		"    cmd: \"llama-server -c 16\" # comment\n",
	} {
		input := "models:\n  model:\n" + line
		got, err := PreviewDocument("local", "model", []byte(input), CommandSettings{ContextSize: &ctx})
		if err != nil || string(got.candidate) != strings.Replace(input, "-c 16", "-c 32", 1) {
			t.Fatalf("line %q: candidate=%q error=%v", line, got.candidate, err)
		}
	}
}

func TestPreviewDocumentResolvesFoldedMacrosButOnlyEditsModelLocalValues(t *testing.T) {
	input := "macros:\n" +
		"  executable: llama-server\n" +
		"  base: >-\n" +
		"    ${executable} --host 0.0.0.0 --port ${PORT}\n" +
		"  shared_cache: 1024\n" +
		"models:\n" +
		"  model:\n" +
		"    cmd: >-\n" +
		"      ${base} --ctx-size 8192 --cache-ram ${shared_cache}\n"
	ctx := int32(16384)
	preview := previewDocument(t, "model", []byte(input), CommandSettings{ContextSize: &ctx})
	want := strings.Replace(input, "--ctx-size 8192", "--ctx-size 16384", 1)
	if string(preview.candidate) != want {
		t.Fatalf("candidate changed shared macro or unrelated YAML:\n%s", preview.candidate)
	}
	snapshot, err := ReadSettingsDocument("local", "model", []byte(input))
	if err != nil || snapshot.Settings.ContextSize == nil || *snapshot.Settings.ContextSize != 8192 ||
		snapshot.Settings.CacheRAM == nil || *snapshot.Settings.CacheRAM != 1024 {
		t.Fatalf("resolved settings = %+v, %v", snapshot.Settings, err)
	}
	cache := int32(2048)
	if _, err := PreviewDocument("local", "model", []byte(input), CommandSettings{CacheRAM: &cache}); err == nil ||
		!strings.Contains(err.Error(), "shared macro") {
		t.Fatalf("shared macro setting was mutable per model: %v", err)
	}
}

func TestReadSettingsResolvesModelMacroOverridesAndRejectsUnknownExpansion(t *testing.T) {
	input := "macros: {base: 'llama-server --port ${PORT}', ctx: 8192}\n" +
		"models:\n" +
		"  model:\n" +
		"    macros: {ctx: 16384}\n" +
		"    cmd: >-\n" +
		"      ${base} --ctx-size ${ctx}\n"
	snapshot, err := ReadSettingsDocument("local", "model", []byte(input))
	if err != nil || snapshot.Settings.ContextSize == nil || *snapshot.Settings.ContextSize != 16384 {
		t.Fatalf("model macro override = %+v, %v", snapshot.Settings, err)
	}
	unknown := "macros: {base: 'llama-server --port ${PORT}'}\n" +
		"models: {model: {cmd: '${base} --ctx-size ${env.MISSING}'}}\n"
	if _, err := ReadSettingsDocument("local", "model", []byte(unknown)); err == nil {
		t.Fatal("accepted unresolved environment expansion")
	}
	cyclic := "macros: {first: '${second}', second: '${first}'}\nmodels: {model: {cmd: '${first} --ctx-size 8'}}\n"
	if _, err := ReadSettingsDocument("local", "model", []byte(cyclic)); err == nil {
		t.Fatal("accepted cyclic command macros")
	}
}

func TestPreviewDocumentPreservesMultilineFoldedCommandAndNestedMacros(t *testing.T) {
	input := "macros:\n" +
		"  llama_base: >-\n" +
		"    llama-server --host 0.0.0.0 --port ${PORT}\n" +
		"  llama_chat: >-\n" +
		"    ${llama_base} --reasoning-preserve\n" +
		"models:\n" +
		"  model:\n" +
		"    cmd: >\n" +
		"      ${llama_chat}\n" +
		"      --ctx-size 8192\n" +
		"      --fit on\n" +
		"      --fit-ctx 262144\n" +
		"      --fit-target 120\n" +
		"      --cache-ram 4096\n" +
		"      --model /models/example.gguf\n"
	ctx := int32(16384)
	preview := previewDocument(t, "model", []byte(input), CommandSettings{ContextSize: &ctx})
	want := strings.Replace(input, "--ctx-size 8192", "--ctx-size 16384", 1)
	if string(preview.candidate) != want {
		t.Fatalf("multiline candidate changed unrelated scalar bytes:\n%s", preview.candidate)
	}
	snapshot, err := ReadSettingsDocument("local", "model", []byte(input))
	if err != nil || snapshot.Settings.ContextSize == nil || *snapshot.Settings.ContextSize != 8192 ||
		snapshot.Settings.Fit == nil || !*snapshot.Settings.Fit || snapshot.Settings.CacheRAM == nil || *snapshot.Settings.CacheRAM != 4096 {
		t.Fatalf("nested macro settings = %+v, %v", snapshot.Settings, err)
	}
}

func TestPreviewDocumentBatchSettingsRoundTrip(t *testing.T) {
	input := []byte("models: {model: {cmd: 'llama-server -b 1024 -ub 512 --port 8080'}}\n")
	value := int32(2048)
	preview := previewDocument(t, "model", input, CommandSettings{Batch: &value})
	want := strings.Replace(string(input), "-b 1024 -ub 512", "-b 2048 -ub 512", 1)
	if string(preview.candidate) != want {
		t.Fatalf("unexpected candidate: %q", preview.candidate)
	}
	if len(preview.Changes) != 1 || preview.Changes[0] != (SettingChange{Setting: "batch", Before: "1024", After: "2048"}) {
		t.Fatalf("unexpected changes: %#v", preview.Changes)
	}
	snapshot, err := ReadSettingsDocument("local", "model", []byte(want))
	if err != nil || snapshot.Settings.Batch == nil || *snapshot.Settings.Batch != 2048 ||
		snapshot.Settings.Ubatch == nil || *snapshot.Settings.Ubatch != 512 {
		t.Fatalf("batch settings not read back: %+v, %v", snapshot.Settings, err)
	}
}

func TestReadSettingsDocumentRejectsOutOfRangeBatchValues(t *testing.T) {
	for _, command := range []string{
		"llama-server -b 0",
		"llama-server -b 4097",
		"llama-server -ub 5000",
	} {
		t.Run(command, func(t *testing.T) {
			if _, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: '"+command+"'}}")); err == nil {
				t.Fatal("accepted out-of-range batch value")
			}
		})
	}
	accepted, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: 'llama-server -b 1 -ub 4096'}}"))
	if err != nil || accepted.Settings.Batch == nil || *accepted.Settings.Batch != 1 ||
		accepted.Settings.Ubatch == nil || *accepted.Settings.Ubatch != 4096 {
		t.Fatalf("rejected boundary batch values: %+v, %v", accepted.Settings, err)
	}
}

func TestPreviewDocumentBatchMacroSourceIsNotEditable(t *testing.T) {
	input := "macros:\n" +
		"  base: llama-server --host 0.0.0.0 --port ${PORT}\n" +
		"  shared_batch: 1024\n" +
		"models:\n" +
		"  model:\n" +
		"    cmd: >-\n" +
		"      ${base} -b ${shared_batch}\n"
	value := int32(2048)
	if _, err := PreviewDocument("local", "model", []byte(input), CommandSettings{Batch: &value}); err == nil ||
		!strings.Contains(err.Error(), "shared macro") {
		t.Fatalf("macro-derived batch value was mutable per model: %v", err)
	}
	snapshot, err := ReadSettingsDocument("local", "model", []byte(input))
	if err != nil || snapshot.Settings.Batch == nil || *snapshot.Settings.Batch != 1024 {
		t.Fatalf("macro batch setting not read: %+v, %v", snapshot.Settings, err)
	}
}

func TestPreviewDocumentParallelRoundTrip(t *testing.T) {
	input := []byte("models: {model: {cmd: 'llama-server --parallel 4 --port 8080'}}\n")
	auto := int32(-1)
	preview := previewDocument(t, "model", input, CommandSettings{Parallel: &auto})
	want := strings.Replace(string(input), "--parallel 4", "--parallel -1", 1)
	if string(preview.candidate) != want {
		t.Fatalf("unexpected candidate: %q", preview.candidate)
	}
	if len(preview.Changes) != 1 || preview.Changes[0] != (SettingChange{Setting: "parallel", Before: "4", After: "-1"}) {
		t.Fatalf("unexpected changes: %#v", preview.Changes)
	}
	snapshot, err := ReadSettingsDocument("local", "model", []byte(want))
	if err != nil || snapshot.Settings.Parallel == nil || *snapshot.Settings.Parallel != -1 {
		t.Fatalf("parallel not read back: %+v, %v", snapshot.Settings, err)
	}
	slots := int32(3)
	preview = previewDocument(t, "model", []byte(want), CommandSettings{Parallel: &slots})
	if !strings.Contains(string(preview.candidate), "--parallel 3") {
		t.Fatalf("parallel slot edit not applied: %q", preview.candidate)
	}
}

func TestReadSettingsDocumentRejectsInvalidExistingParallel(t *testing.T) {
	for _, command := range []string{
		"llama-server --parallel 0",
		"llama-server --parallel -2",
	} {
		t.Run(command, func(t *testing.T) {
			if _, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: '"+command+"'}}")); err == nil {
				t.Fatal("accepted invalid existing parallel value")
			}
		})
	}
	accepted, err := ReadSettingsDocument("local", "example", []byte("models: {example: {cmd: 'llama-server --parallel -1'}}"))
	if err != nil || accepted.Settings.Parallel == nil || *accepted.Settings.Parallel != -1 {
		t.Fatalf("rejected valid parallel -1: %+v, %v", accepted.Settings, err)
	}
}

func TestPreviewDocumentParallelMacroSourceIsNotEditable(t *testing.T) {
	input := "macros:\n" +
		"  base: llama-server --host 0.0.0.0 --port ${PORT}\n" +
		"  shared_slots: 4\n" +
		"models:\n" +
		"  model:\n" +
		"    cmd: >-\n" +
		"      ${base} --parallel ${shared_slots}\n"
	value := int32(2)
	if _, err := PreviewDocument("local", "model", []byte(input), CommandSettings{Parallel: &value}); err == nil ||
		!strings.Contains(err.Error(), "shared macro") {
		t.Fatalf("macro-derived parallel value was mutable per model: %v", err)
	}
	snapshot, err := ReadSettingsDocument("local", "model", []byte(input))
	if err != nil || snapshot.Settings.Parallel == nil || *snapshot.Settings.Parallel != 4 {
		t.Fatalf("macro parallel setting not read: %+v, %v", snapshot.Settings, err)
	}
}

func TestPreviewDocumentPreservesUnrelatedAnchorsAndUnicode(t *testing.T) {
	input := "shared: &shared {description: 'keep'}\nmodels: {mödél: {metadata: *shared, cmd: 'llama-server -c 16'}}\n"
	ctx := int32(32)
	got := previewDocument(t, "mödél", []byte(input), CommandSettings{ContextSize: &ctx})
	if string(got.candidate) != strings.Replace(input, "-c 16", "-c 32", 1) {
		t.Fatalf("unexpected result: %q", got.candidate)
	}
}

func TestPreviewDocumentRejectsUnsafeOrAmbiguousYAML(t *testing.T) {
	ctx := int32(32)
	tests := map[string]string{
		"duplicate models": "models: {}\nmodels: {model: {cmd: llama-server -c 16}}\n",
		"duplicate model":  "models: {model: {cmd: llama-server -c 16}, model: {cmd: llama-server -c 8}}\n",
		"duplicate cmd":    "models: {model: {cmd: llama-server -c 16, cmd: llama-server -c 8}}\n",
		"aliased model":    "base: &base {cmd: llama-server -c 16}\nmodels: {model: *base}\n",
		"anchored model":   "models: {model: &base {cmd: llama-server -c 16}, other: *base}\n",
		"anchored command": "models: {model: {cmd: &cmd llama-server -c 16}, other: {cmd: *cmd}}\n",
		"merged model":     "base: &base {cmd: llama-server -c 16}\nmodels: {model: {<<: *base, cmd: llama-server -c 8}}\n",
		"missing model":    "models: {other: {cmd: llama-server -c 16}}\n",
		"multiple docs":    "models: {model: {cmd: llama-server -c 16}}\n---\nmodels: {}\n",
		"invalid yaml":     "models: {model: [\n",
		"block command":    "models:\n  model:\n    cmd: |\n      llama-server -c 16\n",
		"escaped scalar":   "models: {model: {cmd: \"llama-server\\t-c 16\"}}\n",
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := PreviewDocument("local", "model", []byte(input), CommandSettings{ContextSize: &ctx}); err == nil {
				t.Fatal("accepted unsupported input")
			}
			if _, err := ReadSettingsDocument("local", "model", []byte(input)); err == nil {
				t.Fatal("read accepted unsupported input")
			}
		})
	}
}

func TestPreviewDocumentBoundsAndBindsInput(t *testing.T) {
	ctx := int32(32)
	input := []byte("models: {model: {cmd: llama-server -c 16}}\n")
	original := previewDocument(t, "model", input, CommandSettings{ContextSize: &ctx})
	changed := append(append([]byte(nil), input...), []byte("# external edit\n")...)
	other := previewDocument(t, "model", changed, CommandSettings{ContextSize: &ctx})
	if original.Revision == other.Revision {
		t.Fatal("revision did not change")
	}
	for _, data := range [][]byte{nil, []byte(strings.Repeat("x", maxConfigBytes+1)), {0xff}} {
		if _, err := PreviewDocument("local", "model", data, CommandSettings{ContextSize: &ctx}); err == nil {
			t.Fatal("accepted invalid configuration")
		}
	}
	for _, target := range []string{"../target", ".", ".."} {
		if _, err := PreviewDocument(target, "model", input, CommandSettings{ContextSize: &ctx}); err == nil {
			t.Fatalf("accepted target path %q", target)
		}
	}
}
