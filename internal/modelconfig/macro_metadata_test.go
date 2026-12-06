package modelconfig

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestReadMacroMetadataReportsTypedDeclarationsInOrder(t *testing.T) {
	input := "macros:\n" +
		"  base: 'llama-server --port ${PORT}'\n" +
		"  ctx: 8192\n" +
		"  ratio: 0.75\n" +
		"  flag: true\n" +
		"  token: '${env.SECRET_TOKEN}'\n" +
		"models:\n" +
		"  model:\n" +
		"    macros:\n" +
		"      ctx: 16384\n" +
		"      extra: 'value'\n"
	snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	assertSourceRevision(t, []byte(input), snapshot.Revision)
	if snapshot.Coverage != MacroMetadataCoverageDependenciesAndUseSites {
		t.Fatalf("coverage = %q", snapshot.Coverage)
	}
	if len(snapshot.Definitions) != 7 {
		t.Fatalf("definitions = %+v", snapshot.Definitions)
	}
	want := []MacroMetadataDefinition{
		{Name: "base", Scope: MacroScopeGlobal, Type: MacroTypeString, Order: 0, EffectiveOrder: intPtr(1),
			References: []string{"PORT"}, ForwardReferences: []string{}},
		{Name: "ctx", Scope: MacroScopeGlobal, Type: MacroTypeInt, Order: 1},
		{Name: "ratio", Scope: MacroScopeGlobal, Type: MacroTypeFloat, Order: 2, EffectiveOrder: intPtr(3)},
		{Name: "flag", Scope: MacroScopeGlobal, Type: MacroTypeBool, Order: 3, EffectiveOrder: intPtr(4)},
		{Name: "token", Scope: MacroScopeGlobal, Type: MacroTypeString, Order: 4, EffectiveOrder: intPtr(5),
			EnvReferences: []string{"SECRET_TOKEN"}},
		{Name: "ctx", Scope: MacroScopeModel, Type: MacroTypeInt, Order: 0, EffectiveOrder: intPtr(2), OverridesGlobal: true},
		{Name: "extra", Scope: MacroScopeModel, Type: MacroTypeString, Order: 1, EffectiveOrder: intPtr(6)},
	}
	for i, declaration := range snapshot.Definitions {
		references := declaration.References
		if references == nil {
			references = []string{}
		}
		envReferences := declaration.EnvReferences
		if envReferences == nil {
			envReferences = []string{}
		}
		forwardReferences := declaration.ForwardReferences
		if forwardReferences == nil {
			forwardReferences = []string{}
		}
		if declaration.Name != want[i].Name || declaration.Scope != want[i].Scope ||
			declaration.Type != want[i].Type || declaration.Order != want[i].Order ||
			!equalOrders(declaration.EffectiveOrder, want[i].EffectiveOrder) ||
			declaration.OverridesGlobal != want[i].OverridesGlobal ||
			declaration.SelfReference != want[i].SelfReference ||
			!slices.Equal(references, want[i].References) ||
			!slices.Equal(forwardReferences, want[i].ForwardReferences) ||
			!slices.Equal(envReferences, want[i].EnvReferences) {
			t.Fatalf("definition %d = %+v, want %+v", i, declaration, want[i])
		}
	}
}

func intPtr(value int) *int { return &value }

func equalOrders(got, want *int) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return *got == *want
}

func TestReadMacroMetadataClassifiesEffectiveReferenceOrder(t *testing.T) {
	// Effective positions mirror commandMacros: MODEL_ID is index 0, globals
	// append at 1..N, a model override keeps the global position, and model-only
	// definitions append after all globals.
	input := "macros:\n" +
		"  first: '${second} ${MODEL_ID} ${PORT} ${PID}'\n" +
		"  second: 'x ${first}'\n" +
		"  self: '${self} ${self}'\n" +
		"models:\n" +
		"  model:\n" +
		"    macros:\n" +
		"      second: '16 ${first}'\n" +
		"      added: '${first} ${second}'\n"
	snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Definitions) != 5 {
		t.Fatalf("definitions = %+v", snapshot.Definitions)
	}
	// first: global order 0 -> effective 1. References: second (effective 2,
	// forward), MODEL_ID (effective 0, not forward), PORT/PID (no effective
	// position, never forward).
	first := snapshot.Definitions[0]
	if first.EffectiveOrder == nil || *first.EffectiveOrder != 1 || first.SelfReference {
		t.Fatalf("first definition = %+v", first)
	}
	if !slices.Equal(first.References, []string{"second", "MODEL_ID", "PORT", "PID"}) ||
		!slices.Equal(first.ForwardReferences, []string{"second"}) {
		t.Fatalf("first references = %+v forward = %+v", first.References, first.ForwardReferences)
	}
	// second: global order 1, effective slot 2, but shadowed by the model
	// override: effective_order omitted and no self/forward diagnostics.
	second := snapshot.Definitions[1]
	if second.EffectiveOrder != nil || len(second.ForwardReferences) != 0 || second.SelfReference {
		t.Fatalf("shadowed second definition = %+v", second)
	}
	// self: effective 3; self-reference is reported, never forward.
	self := snapshot.Definitions[2]
	if self.EffectiveOrder == nil || *self.EffectiveOrder != 3 || !self.SelfReference ||
		len(self.ForwardReferences) != 0 || !slices.Equal(self.References, []string{"self"}) {
		t.Fatalf("self definition = %+v", self)
	}
	// Model override of second keeps the global effective slot 2; its
	// reference to first (effective 1) is not forward.
	override := snapshot.Definitions[3]
	if !override.OverridesGlobal || override.EffectiveOrder == nil || *override.EffectiveOrder != 2 ||
		len(override.ForwardReferences) != 0 {
		t.Fatalf("override definition = %+v", override)
	}
	// Model-only appended after globals: effective 4. References to first and
	// second are both earlier, not forward.
	added := snapshot.Definitions[4]
	if added.EffectiveOrder == nil || *added.EffectiveOrder != 4 || len(added.ForwardReferences) != 0 {
		t.Fatalf("appended definition = %+v", added)
	}
	public, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, suppressed := range []string{"MODEL_ID", "PORT", "PID"} {
		if !strings.Contains(string(public), suppressed) {
			t.Fatalf("reserved runtime reference %q missing: %s", suppressed, public)
		}
	}
}

func TestReadMacroMetadataNeverExposesDeclarationValues(t *testing.T) {
	input := "macros:\n" +
		"  secret: 'sk-literal-secret-value'\n" +
		"  token: '${env.HIDDEN_TOKEN}'\n" +
		"models: {model: {macros: {secret: 'override-secret'}}}\n"
	snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecretLeak(t, "macro metadata", snapshot,
		"sk-literal-secret-value", "override-secret")
	public, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	// The env reference NAME is reported; no resolved value ever appears.
	if !strings.Contains(string(public), `"env_references":["HIDDEN_TOKEN"]`) {
		t.Fatalf("env reference name missing: %s", public)
	}
}

func TestReadMacroMetadataRejectsInvalidDeclarations(t *testing.T) {
	tests := map[string]string{
		"null value":      "macros: {base: null}\nmodels: {model: {cmd: x}}\n",
		"sequence value":  "macros: {base: [a]}\nmodels: {model: {cmd: x}}\n",
		"mapping value":   "macros: {base: {a: b}}\nmodels: {model: {cmd: x}}\n",
		"duplicate name":  "macros: {base: a, base: b}\nmodels: {model: {cmd: x}}\n",
		"invalid name":    "macros: {'bad name!': a}\nmodels: {model: {cmd: x}}\n",
		"long name":       "macros: {" + strings.Repeat("a", 64) + ": x}\nmodels: {model: {cmd: x}}\n",
		"anchored value":  "macros: {base: &a x}\nmodels: {model: {cmd: x}}\n",
		"aliased mapping": "macros: &m {base: x}\nmodels: {model: {macros: *m, cmd: x}}\n",
		"aliased value":   "models: {model: {macros: {base: &v x, other: *v}, cmd: x}}\n",
		"missing model":   "models: {other: {cmd: x}}\n",
		"invalid target":  "models: {model: {cmd: x}}\n",
		"invalid yaml":    "macros: [\nmodels: {model: {cmd: x}}\n",
		"multiple docs":   "macros: {base: x}\nmodels: {model: {cmd: x}}\n---\nmodels: {}\n",
		"secret in error": "macros: {'bad name!': sk-literal-secret-value}\nmodels: {model: {cmd: x}}\n",
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			targetID, modelID := "local", "model"
			if name == "invalid target" {
				targetID, modelID = "../target", "model"
			}
			_, err := ReadMacroMetadataDocument(targetID, modelID, []byte(input))
			if err == nil {
				t.Fatal("accepted unsupported macro declaration")
			}
			if strings.Contains(err.Error(), "sk-literal-secret-value") {
				t.Fatalf("error leaked source value: %v", err)
			}
		})
	}
}

func TestReadMacroMetadataSuppressesNonconformingMarkerContents(t *testing.T) {
	// Malformed marker and undeclared identifier both carry a unique sentinel;
	// neither may appear in JSON or error output. The undeclared name is a
	// valid identifier, so only correlation with declared symbols suppresses it.
	input := "macros:\n" +
		"  a: 'x ${LEAK-SENTINEL-9f3x with spaces} y'\n" +
		"  b: 'x ${undeclared_sentinel} y'\n" +
		"  c: '${env.bad-name}'\n" +
		"  d: 'real ${e} dep'\n" +
		"  e: 1\n" +
		"models: {model: {cmd: 'x'}}\n"
	snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	public, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	text := string(public)
	for _, suppressed := range []string{"LEAK-SENTINEL-9f3x", "undeclared_sentinel", "bad-name", "with spaces"} {
		if strings.Contains(text, suppressed) {
			t.Fatalf("malformed marker leaked %q: %s", suppressed, text)
		}
	}
	if len(snapshot.Definitions) != 5 {
		t.Fatalf("definitions = %+v", snapshot.Definitions)
	}
	// The valid declared dependency is preserved.
	if got := snapshot.Definitions[3].References; len(got) != 1 || got[0] != "e" {
		t.Fatalf("declared reference not preserved: %+v", snapshot.Definitions[3])
	}
	for _, declaration := range snapshot.Definitions[:3] {
		if len(declaration.References) != 0 || len(declaration.EnvReferences) != 0 {
			t.Fatalf("suppressed marker reported: %+v", declaration)
		}
	}
}

func TestReadMacroMetadataErrorsNeverContainMarkerContents(t *testing.T) {
	input := "macros: {'bad name!': 'LEAK-SENTINEL-9f3x'}\nmodels: {model: {cmd: x}}\n"
	_, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err == nil {
		t.Fatal("accepted invalid macro declaration")
	}
	if strings.Contains(err.Error(), "LEAK-SENTINEL-9f3x") {
		t.Fatalf("error leaked marker contents: %v", err)
	}
}

func TestReadMacroMetadataAbsentMacrosIsSuccess(t *testing.T) {
	input := "models: {model: {cmd: 'llama-server -c 8'}}\n"
	snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Definitions) != 0 || snapshot.Coverage != MacroMetadataCoverageDependenciesAndUseSites {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
}

func TestReadMacroMetadataScansSharedRootUseSites(t *testing.T) {
	input := "macros:\n" +
		"  dep: 'shared'\n" +
		"logLevel: '${dep}'\n" +
		"apiKeys:\n" +
		"  - '${dep}'\n" +
		"peers:\n" +
		"  p1: '${dep}'\n" +
		"models:\n" +
		"  model:\n" +
		"    cmd: 'server'\n"
	snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Definitions) != 1 {
		t.Fatalf("definitions = %+v", snapshot.Definitions)
	}
	def := snapshot.Definitions[0]
	if len(def.UseSites) != 3 {
		t.Fatalf("use sites = %+v", def.UseSites)
	}
	want := []string{"logLevel", "apiKeys[0]", "peers[0]"}
	for i, site := range def.UseSites {
		if site.Scope != "global" || site.Path != want[i] ||
			!slices.Equal(site.References, []string{"dep"}) || len(site.EnvReferences) != 0 {
			t.Fatalf("use site %d = %+v, want path %q", i, site, want[i])
		}
	}
}

func TestReadMacroMetadataRootScanExcludesModelLocalNames(t *testing.T) {
	// The shared-root scan recognizes global declarations and reserved names
	// only, so a root-level marker naming a model-local macro is suppressed.
	input := "macros:\n" +
		"  dep: 'x'\n" +
		"logLevel: '${local}'\n" +
		"models:\n" +
		"  model:\n" +
		"    macros:\n" +
		"      local: 'y'\n" +
		"    cmd: '${local}'\n"
	snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Definitions) != 2 {
		t.Fatalf("definitions = %+v", snapshot.Definitions)
	}
	if len(snapshot.Definitions[0].UseSites) != 0 {
		t.Fatalf("root-level model-local reference leaked: %+v", snapshot.Definitions[0].UseSites)
	}
	local := snapshot.Definitions[1]
	if len(local.UseSites) != 1 || local.UseSites[0].Scope != "model" ||
		local.UseSites[0].Path != "cmd" || !slices.Equal(local.UseSites[0].References, []string{"local"}) {
		t.Fatalf("model use site = %+v", local.UseSites)
	}
}

func TestReadMacroMetadataScansModelUseSites(t *testing.T) {
	input := "macros:\n" +
		"  dep: 'x'\n" +
		"models:\n" +
		"  model:\n" +
		"    cmd: 'a ${dep}'\n" +
		"    cmdStop: 'b ${dep}'\n" +
		"    proxy: 'c ${dep}'\n" +
		"    checkEndpoint: '/d ${dep}'\n" +
		"    metadata:\n" +
		"      note: 'e ${dep}'\n"
	snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	def := snapshot.Definitions[0]
	if len(def.UseSites) != 5 {
		t.Fatalf("use sites = %+v", def.UseSites)
	}
	want := []string{"cmd", "cmdStop", "proxy", "checkEndpoint", "metadata[0]"}
	for i, site := range def.UseSites {
		if site.Scope != "model" || site.Path != want[i] ||
			!slices.Equal(site.References, []string{"dep"}) {
			t.Fatalf("use site %d = %+v, want path %q", i, site, want[i])
		}
	}
}

func TestReadMacroMetadataSetParamsByIDKeysUsePositionalPaths(t *testing.T) {
	input := "macros:\n" +
		"  dep: 'x'\n" +
		"models:\n" +
		"  model:\n" +
		"    filters:\n" +
		"      setParamsByID:\n" +
		"        '${dep}-suffix': {temp: 0.7}\n"
	snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	def := snapshot.Definitions[0]
	if len(def.UseSites) != 1 {
		t.Fatalf("use sites = %+v", def.UseSites)
	}
	site := def.UseSites[0]
	if site.Scope != "model" || site.Path != "filters.setParamsByID[0]" ||
		!slices.Equal(site.References, []string{"dep"}) {
		t.Fatalf("setParamsByID use site = %+v", site)
	}
	public, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(public), "${dep}-suffix") {
		t.Fatalf("raw mapping key leaked: %s", public)
	}
}

func TestReadMacroMetadataUseSitesSuppressUnknownContent(t *testing.T) {
	input := "macros:\n" +
		"  dep: 'x'\n" +
		"models:\n" +
		"  model:\n" +
		"    cmd: '${dep} ${undeclared_sentinel} LEAK-9f3x'\n" +
		"    sk-secret-key: '${dep}'\n"
	snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	def := snapshot.Definitions[0]
	if len(def.UseSites) != 2 {
		t.Fatalf("use sites = %+v", def.UseSites)
	}
	for _, site := range def.UseSites {
		if !slices.Equal(site.References, []string{"dep"}) || len(site.EnvReferences) != 0 {
			t.Fatalf("suppressed marker reported: %+v", site)
		}
	}
	assertNoSecretLeak(t, "macro metadata use sites", snapshot,
		"undeclared_sentinel", "LEAK-9f3x", "sk-secret-key")
}

func TestReadMacroMetadataEnvReferenceNamesOnly(t *testing.T) {
	input := "macros:\n" +
		"  dep: 'x'\n" +
		"models:\n" +
		"  model:\n" +
		"    cmd: '${dep} ${env.SECRET_TOKEN}'\n"
	t.Setenv("SECRET_TOKEN", "resolved-secret-value")
	snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	def := snapshot.Definitions[0]
	if len(def.UseSites) != 1 {
		t.Fatalf("use sites = %+v", def.UseSites)
	}
	site := def.UseSites[0]
	if !slices.Equal(site.References, []string{"dep"}) ||
		!slices.Equal(site.EnvReferences, []string{"SECRET_TOKEN"}) {
		t.Fatalf("env reference = %+v", site)
	}
	assertNoSecretLeak(t, "macro metadata env reference", snapshot, "resolved-secret-value")
}

func TestReadMacroMetadataNestedMarkersContextFree(t *testing.T) {
	// Upstream substitutes markers context-free (unanchored regex plus
	// strings.Contains/ReplaceAll), so an inner marker inside a malformed
	// outer marker is a real reference and must be surfaced.
	t.Run("nested macro marker in cmd", func(t *testing.T) {
		input := "macros:\n" +
			"  dep: 'x'\n" +
			"models:\n" +
			"  model:\n" +
			"    cmd: '${${dep}}'\n"
		snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
		if err != nil {
			t.Fatal(err)
		}
		def := snapshot.Definitions[0]
		if len(def.UseSites) != 1 {
			t.Fatalf("use sites = %+v", def.UseSites)
		}
		site := def.UseSites[0]
		if !slices.Equal(site.References, []string{"dep"}) || len(site.EnvReferences) != 0 {
			t.Fatalf("nested marker site = %+v", site)
		}
	})
	t.Run("nested env marker records name only", func(t *testing.T) {
		// Env names have no declaration row to attach to; they surface only
		// on the declaring definition, and only as the name — never the value.
		input := "macros:\n" +
			"  token: '${${env.FOO}}'\n" +
			"models:\n" +
			"  model:\n" +
			"    cmd: 'x'\n"
		t.Setenv("FOO", "nested-leak-value")
		snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
		if err != nil {
			t.Fatal(err)
		}
		def := snapshot.Definitions[0]
		if len(def.References) != 0 || !slices.Equal(def.EnvReferences, []string{"FOO"}) {
			t.Fatalf("nested env declaration = %+v", def)
		}
		assertNoSecretLeak(t, "nested env marker", snapshot, "nested-leak-value")
	})
	t.Run("nested self reference in declaration", func(t *testing.T) {
		input := "macros:\n" +
			"  self: '${${self}}'\n" +
			"models:\n" +
			"  model:\n" +
			"    cmd: 'x'\n"
		snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
		if err != nil {
			t.Fatal(err)
		}
		def := snapshot.Definitions[0]
		if !def.SelfReference || !slices.Equal(def.References, []string{"self"}) {
			t.Fatalf("declaration = %+v", def)
		}
	})
	t.Run("malformed outer before valid env marker", func(t *testing.T) {
		input := "macros:\n" +
			"  token: '${oops ${env.FOO}'\n" +
			"models:\n" +
			"  model:\n" +
			"    cmd: 'x'\n"
		t.Setenv("FOO", "outer-leak-value")
		snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
		if err != nil {
			t.Fatal(err)
		}
		def := snapshot.Definitions[0]
		if len(def.References) != 0 || !slices.Equal(def.EnvReferences, []string{"FOO"}) {
			t.Fatalf("malformed outer declaration = %+v", def)
		}
		assertNoSecretLeak(t, "malformed outer marker", snapshot, "outer-leak-value")
	})
}

func TestReadMacroMetadataAttachesUseSitesToEffectiveDefinitionOnly(t *testing.T) {
	// Attachment follows expansion scope. The root logLevel site expands with
	// global declarations only, so it attaches to the global dep row even
	// though the selected model shadows it; the model cmd site attaches to the
	// model override row. Neither row receives the other scope's site.
	input := "macros:\n" +
		"  dep: 'g'\n" +
		"logLevel: '${dep}'\n" +
		"models:\n" +
		"  model:\n" +
		"    macros:\n" +
		"      dep: 'l'\n" +
		"    cmd: '${dep}'\n"
	snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Definitions) != 2 {
		t.Fatalf("definitions = %+v", snapshot.Definitions)
	}
	global, model := snapshot.Definitions[0], snapshot.Definitions[1]
	if global.EffectiveOrder != nil {
		t.Fatalf("shadowed global row = %+v", global)
	}
	if len(global.UseSites) != 1 {
		t.Fatalf("shadowed global row use sites = %+v", global.UseSites)
	}
	rootSite := global.UseSites[0]
	if rootSite.Scope != "global" || rootSite.Path != "logLevel" ||
		!slices.Equal(rootSite.References, []string{"dep"}) || len(rootSite.EnvReferences) != 0 {
		t.Fatalf("global-scope site = %+v", rootSite)
	}
	if model.EffectiveOrder == nil || len(model.UseSites) != 1 {
		t.Fatalf("model override row = %+v", model)
	}
	modelSite := model.UseSites[0]
	if modelSite.Scope != "model" || modelSite.Path != "cmd" ||
		!slices.Equal(modelSite.References, []string{"dep"}) || len(modelSite.EnvReferences) != 0 {
		t.Fatalf("model-scope site = %+v", modelSite)
	}
}

func TestReadMacroMetadataUseSiteAnchorsFailClosed(t *testing.T) {
	input := "macros:\n  dep: 'x'\nmodels:\n  model:\n    cmd: &a 'y ${dep}'\n"
	if _, err := ReadMacroMetadataDocument("local", "model", []byte(input)); err == nil {
		t.Fatal("accepted anchored use-site value")
	}
}

func TestReadMacroMetadataUseSiteCustomScalarTagFailsClosed(t *testing.T) {
	// A custom tag resolves to !hidden, not !!str: the scanner must reject it
	// with a static error instead of silently skipping it while still claiming
	// use-site coverage.
	input := "macros:\n  dep: 'x'\nmodels:\n  model:\n    cmd: !hidden '${dep}'\n"
	_, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err == nil {
		t.Fatal("accepted custom-tagged scalar use site")
	}
	if err.Error() != "unsupported use-site node" {
		t.Fatalf("error = %q, want static message", err.Error())
	}
}

func TestReadMacroMetadataUseSiteCustomSeqTagFailsClosed(t *testing.T) {
	// A custom-tagged sequence is not !!seq; children resolving to !!str must
	// not be scanned under a false coverage claim.
	input := "macros:\n  dep: 'x'\nmodels:\n  model:\n    metadata:\n      note: !hidden ['${dep}']\n"
	_, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err == nil {
		t.Fatal("accepted custom-tagged sequence use site")
	}
	if err.Error() != "unsupported use-site node" {
		t.Fatalf("error = %q, want static message", err.Error())
	}
}

func TestReadMacroMetadataUseSiteOrdinaryScalarsPass(t *testing.T) {
	// Ordinary int, bool, and null values are supported scalars: they scan
	// without error and contribute no references; the string field still does.
	input := "macros:\n  dep: 'x'\nmodels:\n  model:\n" +
		"    ttl: 300\n" +
		"    unlisted: true\n" +
		"    capacities:\n" + // null value resolves to !!null
		"    cmd: '${dep}'\n"
	snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(input))
	if err != nil {
		t.Fatalf("ordinary scalars rejected: %v", err)
	}
	def := snapshot.Definitions[0]
	if len(def.UseSites) != 1 || def.UseSites[0].Path != "cmd" ||
		!slices.Equal(def.UseSites[0].References, []string{"dep"}) {
		t.Fatalf("use sites = %+v", def.UseSites)
	}
}

func TestReadMacroMetadataUseSiteAliasesFailClosed(t *testing.T) {
	input := "macros:\n  dep: 'x'\nmodels:\n  other: &o {cmd: 'y'}\n  model:\n    cmd: *o\n"
	if _, err := ReadMacroMetadataDocument("local", "model", []byte(input)); err == nil {
		t.Fatal("accepted aliased use-site value")
	}
}

func TestReadMacroMetadataUseSiteDepthLimit(t *testing.T) {
	// Nested keys place the reference string at depth 16 (accepted) or 17
	// (rejected).
	deep := func(levels int) string {
		var builder strings.Builder
		builder.WriteString("macros:\n  dep: 'x'\nmodels:\n  model:\n    metadata:\n")
		for i := 0; i < levels; i++ {
			builder.WriteString(strings.Repeat(" ", 6+2*i) + "k" + strconv.Itoa(i) + ":\n")
		}
		builder.WriteString(strings.Repeat(" ", 6+2*levels) + "leaf: '${dep}'\n")
		return builder.String()
	}
	if _, err := ReadMacroMetadataDocument("local", "model", []byte(deep(14))); err != nil {
		t.Fatalf("depth-16 use site rejected: %v", err)
	}
	if _, err := ReadMacroMetadataDocument("local", "model", []byte(deep(15))); err == nil {
		t.Fatal("accepted depth-17 use site")
	}
}

func TestReadMacroMetadataUseSiteCountLimit(t *testing.T) {
	build := func(fields int) string {
		var builder strings.Builder
		builder.WriteString("macros:\n  dep: 'x'\nmodels:\n  model:\n")
		for i := 0; i < fields; i++ {
			builder.WriteString("    f" + strconv.Itoa(i) + ": '${dep}'\n")
		}
		return builder.String()
	}
	snapshot, err := ReadMacroMetadataDocument("local", "model", []byte(build(256)))
	if err != nil {
		t.Fatalf("256 use sites rejected: %v", err)
	}
	if len(snapshot.Definitions[0].UseSites) != 256 {
		t.Fatalf("use sites = %d", len(snapshot.Definitions[0].UseSites))
	}
	if _, err := ReadMacroMetadataDocument("local", "model", []byte(build(257))); err == nil {
		t.Fatal("accepted 257 use sites")
	}
}

func TestReadMacroMetadataUseSiteReferenceLimit(t *testing.T) {
	// Env-only references count toward the pre-attachment source bound but
	// duplicate no per-definition copies, so this exercises the 512 source
	// limit in isolation from the attached-output bound.
	build := func(fields int) string {
		var builder strings.Builder
		builder.WriteString("models:\n  model:\n")
		for i := 0; i < fields; i++ {
			builder.WriteString("    f" + strconv.Itoa(i) + ": '${env.EA} ${env.EB} ${env.EC}'\n")
		}
		return builder.String()
	}
	if _, err := ReadMacroMetadataDocument("local", "model", []byte(build(170))); err != nil {
		t.Fatalf("510 source references rejected: %v", err)
	}
	if _, err := ReadMacroMetadataDocument("local", "model", []byte(build(171))); err == nil {
		t.Fatal("accepted 513 source references")
	}
}

func TestReadMacroMetadataUseSiteAttachedReferenceLimit(t *testing.T) {
	// One site referencing 22 distinct declared macros duplicates its full
	// reference list onto every matched row: 22x22 = 484 attached entries stay
	// within the bound, while 23 duplicates to 529 and must fail with the
	// fixed static error even though the source scan counted only 23.
	build := func(refs int) string {
		var builder strings.Builder
		builder.WriteString("macros:\n")
		for i := 0; i < refs; i++ {
			builder.WriteString("  m" + strconv.Itoa(i) + ": 'v'\n")
		}
		builder.WriteString("models:\n  model:\n    cmd: '")
		for i := 0; i < refs; i++ {
			builder.WriteString("${m" + strconv.Itoa(i) + "} ")
		}
		builder.WriteString("'\n")
		return builder.String()
	}
	if _, err := ReadMacroMetadataDocument("local", "model", []byte(build(22))); err != nil {
		t.Fatalf("484 attached references rejected: %v", err)
	}
	_, err := ReadMacroMetadataDocument("local", "model", []byte(build(23)))
	if err == nil {
		t.Fatal("accepted 529 attached references")
	}
	if err.Error() != "use-site reference limit exceeded" {
		t.Fatalf("error = %q, want static message", err.Error())
	}
}

func TestReadMacroMetadataUseSitePathLimit(t *testing.T) {
	// Fifteen allowlisted nested fields put the reference at depth 16 with a
	// path longer than 256 bytes.
	var builder strings.Builder
	builder.WriteString("macros:\n  dep: 'x'\nmodels:\n  model:\n")
	for i := 0; i < 15; i++ {
		builder.WriteString(strings.Repeat(" ", 4+2*i) + "globalConcurrencyLimit:\n")
	}
	builder.WriteString(strings.Repeat(" ", 34) + "leaf: '${dep}'\n")
	if _, err := ReadMacroMetadataDocument("local", "model", []byte(builder.String())); err == nil {
		t.Fatal("accepted over-long use-site path")
	}
}

// oddMappingNode builds a mapping node with an odd Content length: one valid
// key/value pair plus a trailing key with no value. The yaml.v3 text decoder
// normalizes such shapes into pairs, so this exercises the fail-closed guards
// directly against a node tree that could reach them.
func oddMappingNode() *yaml.Node {
	key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "ORPHAN-SENTINEL-7q2"}
	return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "cmd"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "x"},
		key,
	}}
}

func TestMacroMetadataOddMappingFailsClosed(t *testing.T) {
	known := map[string]bool{"dep": true}
	odd := oddMappingNode()
	even := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "cmd"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "x"},
	}}

	t.Run("root scan", func(t *testing.T) {
		state := &macroMetadataScanState{}
		err := macroMetadataScanRoot(odd, known, state)
		if err == nil {
			t.Fatal("accepted odd-length root mapping")
		}
		if err.Error() != "ambiguous configuration mapping" {
			t.Fatalf("error = %q, want static message", err.Error())
		}
		if strings.Contains(err.Error(), "ORPHAN-SENTINEL-7q2") {
			t.Fatalf("error leaked trailing key: %v", err)
		}
		if len(state.useSites) != 0 {
			t.Fatalf("partial results retained: %+v", state.useSites)
		}
	})

	t.Run("model scan", func(t *testing.T) {
		state := &macroMetadataScanState{}
		err := macroMetadataScanModel(odd, known, state)
		if err == nil {
			t.Fatal("accepted odd-length model mapping")
		}
		if err.Error() != "ambiguous configuration mapping" {
			t.Fatalf("error = %q, want static message", err.Error())
		}
		if len(state.useSites) != 0 {
			t.Fatalf("partial results retained: %+v", state.useSites)
		}
	})

	t.Run("nested value scan", func(t *testing.T) {
		state := &macroMetadataScanState{}
		err := macroMetadataScanValue(odd, "model", known, "metadata", 1, state)
		if err == nil {
			t.Fatal("accepted odd-length nested mapping")
		}
		if err.Error() != "ambiguous use-site mapping" {
			t.Fatalf("error = %q, want static message", err.Error())
		}
		if len(state.useSites) != 0 {
			t.Fatalf("partial results retained: %+v", state.useSites)
		}
	})

	t.Run("setParamsByID keys", func(t *testing.T) {
		// Reconstruct the lookup path with an odd setParamsByID mapping:
		// model -> filters -> setParamsByID -> {pair, orphan key}.
		orphan := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "ORPHAN-SENTINEL-7q2"}
		paramsByID := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "${dep}"},
			{Kind: yaml.MappingNode, Tag: "!!map"},
			orphan,
		}}
		filters := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "setParamsByID"},
			paramsByID,
		}}
		model := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "filters"},
			filters,
		}}
		state := &macroMetadataScanState{}
		err := macroMetadataScanSetParamsByID(model, known, state)
		if err == nil {
			t.Fatal("accepted odd-length setParamsByID mapping")
		}
		if err.Error() != "ambiguous use-site mapping" {
			t.Fatalf("error = %q, want static message", err.Error())
		}
		if strings.Contains(err.Error(), "ORPHAN-SENTINEL-7q2") {
			t.Fatalf("error leaked trailing key: %v", err)
		}
		if len(state.useSites) != 0 {
			t.Fatalf("partial results retained: %+v", state.useSites)
		}
	})

	t.Run("macro declarations", func(t *testing.T) {
		parent := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "macros"},
			oddMappingNode(),
		}}
		_, err := macroMetadataDeclarations(parent, MacroScopeGlobal)
		if err == nil {
			t.Fatal("accepted odd-length macro declaration mapping")
		}
		if err.Error() != "ambiguous macro declaration mapping" {
			t.Fatalf("error = %q, want static message", err.Error())
		}
		if strings.Contains(err.Error(), "ORPHAN-SENTINEL-7q2") {
			t.Fatalf("error leaked trailing key: %v", err)
		}
	})

	t.Run("even mapping accepted", func(t *testing.T) {
		state := &macroMetadataScanState{}
		if err := macroMetadataScanValue(even, "model", known, "metadata", 1, state); err != nil {
			t.Fatalf("even-length mapping rejected: %v", err)
		}
		if len(state.useSites) != 0 {
			t.Fatalf("unexpected use sites: %+v", state.useSites)
		}
	})
}
