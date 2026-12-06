package modelconfig

import (
	"errors"
	"strconv"
	"strings"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/identity"
	"gopkg.in/yaml.v3"
)

// MacroMetadataScope identifies where a macro declaration was made.
type MacroMetadataScope string

const (
	MacroScopeGlobal MacroMetadataScope = "global"
	MacroScopeModel  MacroMetadataScope = "model"
)

// MacroMetadataType is the YAML scalar tag of a macro declaration value.
// Declaration values themselves are never exposed; only the tag is reported.
type MacroMetadataType string

const (
	MacroTypeString MacroMetadataType = "!!str"
	MacroTypeInt    MacroMetadataType = "!!int"
	MacroTypeFloat  MacroMetadataType = "!!float"
	MacroTypeBool   MacroMetadataType = "!!bool"
)

// MacroMetadataCoverage marks what a snapshot claims to cover.
// MacroMetadataCoverageDefinitionsOnly is the legacy declarations-only claim,
// retained for compatibility; successful scans now report
// MacroMetadataCoverageDependenciesAndUseSites.
const MacroMetadataCoverageDefinitionsOnly = "definitions_only"

// MacroMetadataCoverageDependenciesAndUseSites is reported only when the full
// bounded use-site scan succeeded. Coverage is limited to the shared root
// configuration and the selected model: other models are never scanned, so
// this is not an all-model impact analysis.
const MacroMetadataCoverageDependenciesAndUseSites = "dependencies_and_use_sites"

// MacroMetadataDefinition describes one declared macro. No source value is
// included. Order is the declaration index within the macro scope.
// EffectiveOrder is the position implied by the upstream substitution order:
// MODEL_ID occupies index 0, globals append after it in declaration order, a
// model override replaces the same-name global in place, and model-only
// definitions append after all globals. It is omitted when the row is a global
// shadowed by a same-name model definition: that value is not effective for
// the selected model, so no effective position or self/forward diagnostic is
// reported for it. ForwardReferences holds recognized references whose
// effective target position is later than the current definition; references
// to earlier positions and to runtime names without an effective position
// (PORT, PID) are never forward. SelfReference reports a reference to the
// macro's own name. References holds only marker names that exactly match a
// declared macro name or a reserved runtime name (MODEL_ID, PORT, PID);
// malformed or unknown marker contents are suppressed and never reported.
// EnvReferences holds ${env.NAME} marker names that match
// [A-Za-z_][A-Za-z0-9_]*; nothing is resolved against the process environment.
type MacroMetadataDefinition struct {
	Name              string                 `json:"name"`
	Scope             MacroMetadataScope     `json:"scope"`
	Type              MacroMetadataType      `json:"type"`
	Order             int                    `json:"order"`
	EffectiveOrder    *int                   `json:"effective_order,omitempty"`
	OverridesGlobal   bool                   `json:"overrides_global"`
	SelfReference     bool                   `json:"self_reference"`
	References        []string               `json:"references"`
	ForwardReferences []string               `json:"forward_references"`
	EnvReferences     []string               `json:"env_references"`
	UseSites          []MacroMetadataUseSite `json:"use_sites"`
}

// MacroMetadataUseSite is one path-only use site of a macro reference within
// the shared root configuration or the selected model. Scope indicates where
// the reference was found: "global" for the shared root configuration,
// "model" for the selected model. Path is a fixed-format string built from
// allowlisted schema field names and positional segments; it never contains a
// raw mapping key, and positional segments replace any non-allowlisted key.
// References and EnvReferences hold only recognized names (declared macros,
// reserved runtime names, or valid environment identifiers). No value, raw
// YAML, raw mapping key, or resolved environment value is included. Coverage
// is limited to the shared root and the selected model: other models are never
// scanned, so this is not an all-model impact analysis.
type MacroMetadataUseSite struct {
	Scope         string   `json:"scope"`
	Path          string   `json:"path"`
	References    []string `json:"references"`
	EnvReferences []string `json:"env_references"`
}

// MacroMetadataSnapshot is a metadata-only view of macro declarations for one
// model. It reports coverage explicitly so callers cannot present it as full
// viewer coverage.
type MacroMetadataSnapshot struct {
	TargetID    string                    `json:"target_id"`
	ModelID     string                    `json:"model_id"`
	Revision    string                    `json:"revision"`
	Coverage    string                    `json:"coverage"`
	Definitions []MacroMetadataDefinition `json:"definitions"`
}

// ReadMacroMetadataDocument parses global and model-scoped macro declarations
// without exposing any declaration value. The target identifier is a
// caller-provided identity, not a path.
func ReadMacroMetadataDocument(targetID, modelID string, data []byte) (MacroMetadataSnapshot, error) {
	if !identity.ValidNodeID(targetID) || targetID == "." || targetID == ".." ||
		modelID == "" || !identity.ValidModelComponent(modelID) {
		return MacroMetadataSnapshot{}, errors.New("invalid target or model identity")
	}
	root, err := parseConfigDocument(data)
	if err != nil {
		return MacroMetadataSnapshot{}, err
	}
	models, err := mappingValue(root, "models")
	if err != nil {
		return MacroMetadataSnapshot{}, err
	}
	model, err := mappingValue(models, modelID)
	if err != nil {
		return MacroMetadataSnapshot{}, err
	}
	global, err := macroMetadataDeclarations(root, MacroScopeGlobal)
	if err != nil {
		return MacroMetadataSnapshot{}, err
	}
	local, err := macroMetadataDeclarations(model, MacroScopeModel)
	if err != nil {
		return MacroMetadataSnapshot{}, err
	}
	knownNames := make(map[string]bool, len(global)+len(local)+3)
	for _, declaration := range global {
		knownNames[declaration.Name] = true
	}
	for _, declaration := range local {
		knownNames[declaration.Name] = true
	}
	// Reserved runtime macros from the substitution path in command_config.go.
	knownNames["MODEL_ID"], knownNames["PORT"], knownNames["PID"] = true, true, true
	// The shared-root scan recognizes global declarations and reserved names
	// only; a model-local name is never a valid root-level reference.
	rootNames := make(map[string]bool, len(global)+3)
	for _, declaration := range global {
		rootNames[declaration.Name] = true
	}
	rootNames["MODEL_ID"], rootNames["PORT"], rootNames["PID"] = true, true, true
	positions := macroMetadataEffectivePositions(global, local)
	shadowed := macroMetadataShadowedNames(global, local)
	globalNames := make(map[string]bool, len(global))
	for _, declaration := range global {
		globalNames[declaration.Name] = true
	}
	definitions := make([]MacroMetadataDefinition, 0, len(global)+len(local))
	definitions = append(definitions, macroMetadataDefinitions(global, MacroScopeGlobal, knownNames, positions, shadowed)...)
	for _, metadata := range macroMetadataDefinitions(local, MacroScopeModel, knownNames, positions, nil) {
		metadata.OverridesGlobal = globalNames[metadata.Name]
		definitions = append(definitions, metadata)
	}
	// Bounded use-site scan over the shared root and the selected model. Any
	// bound or unsupported-node violation fails the entire snapshot; no partial
	// result is returned. Coverage is limited to these two scopes and is not an
	// all-model impact analysis.
	state := &macroMetadataScanState{}
	if err := macroMetadataScanRoot(root, rootNames, state); err != nil {
		return MacroMetadataSnapshot{}, err
	}
	if err := macroMetadataScanModel(model, knownNames, state); err != nil {
		return MacroMetadataSnapshot{}, err
	}
	if err := macroMetadataScanSetParamsByID(model, knownNames, state); err != nil {
		return MacroMetadataSnapshot{}, err
	}
	if err := macroMetadataAttachUseSites(definitions, state.useSites); err != nil {
		return MacroMetadataSnapshot{}, err
	}
	return MacroMetadataSnapshot{
		TargetID: targetID, ModelID: modelID, Revision: sourceRevision(data),
		Coverage:    MacroMetadataCoverageDependenciesAndUseSites,
		Definitions: definitions,
	}, nil
}

// macroMetadataDeclaration is one parsed macro declaration. The value text is
// needed only for reference extraction and never leaves this package.
type macroMetadataDeclaration struct {
	Name  string
	Tag   string
	Value string
}

// macroMetadataDeclarations reads the optional macros mapping of parent in
// declaration order. Values must be plain scalars with a supported tag;
// aliases, anchors, sequences, and mappings fail closed.
func macroMetadataDeclarations(parent *yaml.Node, scope MacroMetadataScope) ([]macroMetadataDeclaration, error) {
	node, err := lookupMappingValue(parent, "macros")
	if err != nil || node == nil {
		return nil, err
	}
	if node.Kind != yaml.MappingNode || node.Tag != "!!map" || node.Anchor != "" {
		return nil, errors.New("unsupported macro declaration mapping")
	}
	if !macroMetadataEvenPairs(node) {
		return nil, errors.New("ambiguous macro declaration mapping")
	}
	if err := validateMapping(node); err != nil {
		return nil, err
	}
	declarations := make([]macroMetadataDeclaration, 0, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		name, value := node.Content[i], node.Content[i+1]
		if name.Kind != yaml.ScalarNode || name.Tag != "!!str" || !validMacroName(name.Value) {
			return nil, errors.New("invalid macro declaration name")
		}
		if value.Kind != yaml.ScalarNode || value.Anchor != "" || !macroMetadataType(value.Tag) {
			return nil, errors.New("unsupported macro declaration value")
		}
		declarations = append(declarations, macroMetadataDeclaration{
			Name:  name.Value,
			Tag:   value.Tag,
			Value: value.Value,
		})
	}
	return declarations, nil
}

// macroMetadataEffectivePositions mirrors the effective substitution order of
// commandMacros: MODEL_ID occupies index 0, globals append after it in
// declaration order starting at index 1, a model definition with a global name
// replaces that global in place, and model-only definitions append after all
// globals in encounter order. Reserved runtime names declared as macros keep
// their declaration-derived position; the derived map never carries values.
func macroMetadataEffectivePositions(global, local []macroMetadataDeclaration) map[string]int {
	positions := make(map[string]int, len(global)+len(local)+1)
	// The implicit MODEL_ID macro always occupies effective index 0.
	positions["MODEL_ID"] = 0
	for i, declaration := range global {
		if _, ok := positions[declaration.Name]; !ok {
			positions[declaration.Name] = i + 1
		}
	}
	appendIndex := len(global) + 1
	for _, declaration := range local {
		if _, ok := positions[declaration.Name]; ok {
			continue
		}
		positions[declaration.Name] = appendIndex
		appendIndex++
	}
	return positions
}

// macroMetadataShadowedNames reports global macro names redefined in model
// scope. For the selected model the override replaces the global entry in
// place, so the global declaration is visible but not effective; its row must
// omit effective_order and self/forward diagnostics.
func macroMetadataShadowedNames(global, local []macroMetadataDeclaration) map[string]bool {
	localNames := make(map[string]bool, len(local))
	for _, declaration := range local {
		localNames[declaration.Name] = true
	}
	shadowed := make(map[string]bool)
	for _, declaration := range global {
		if localNames[declaration.Name] {
			shadowed[declaration.Name] = true
		}
	}
	return shadowed
}

func macroMetadataDefinitions(declarations []macroMetadataDeclaration, scope MacroMetadataScope, knownNames map[string]bool, positions map[string]int, shadowed map[string]bool) []MacroMetadataDefinition {
	definitions := make([]MacroMetadataDefinition, 0, len(declarations))
	for index, declaration := range declarations {
		references, envReferences := macroMetadataReferences(declaration.Value, knownNames)
		shadow := shadowed[declaration.Name]
		selfReference := false
		forwardReferences := make([]string, 0)
		var effectiveOrder *int
		if !shadow {
			position := positions[declaration.Name]
			effectiveOrder = &position
			for _, reference := range references {
				if reference == declaration.Name {
					selfReference = true
					continue
				}
				if target, ok := positions[reference]; ok && target > position {
					forwardReferences = append(forwardReferences, reference)
				}
			}
		}
		definitions = append(definitions, MacroMetadataDefinition{
			Name:              declaration.Name,
			Scope:             scope,
			Type:              MacroMetadataType(declaration.Tag),
			Order:             index,
			EffectiveOrder:    effectiveOrder,
			SelfReference:     selfReference,
			References:        references,
			ForwardReferences: forwardReferences,
			EnvReferences:     envReferences,
		})
	}
	return definitions
}

func macroMetadataType(tag string) bool {
	switch MacroMetadataType(tag) {
	case MacroTypeString, MacroTypeInt, MacroTypeFloat, MacroTypeBool:
		return true
	}
	return false
}

// macroMetadataEvenPairs reports whether a mapping node holds an exact number
// of key/value pairs. An odd Content length means a trailing entry the pair
// loops would silently drop; every scanned or declaration mapping must reject
// it so a coverage claim is never made over an incompletely traversed tree.
func macroMetadataEvenPairs(node *yaml.Node) bool {
	return node != nil && len(node.Content)%2 == 0
}

// macroMetadataUseSiteScalarTag reports whether a resolved scalar tag is
// explicitly supported by the use-site scan. Any other tag — custom tags such
// as !hidden, resolved timestamps, or an unresolved tag — fails closed so an
// unsupported node can never be silently skipped while the snapshot still
// claims use-site coverage.
func macroMetadataUseSiteScalarTag(tag string) bool {
	return tag == "!!null" || macroMetadataType(tag)
}

// macroMetadataReferences extracts marker names from a declaration value
// without resolving them. Extraction is context-free, mirroring upstream's
// unanchored regex and strings.Contains substitution: every "${" opener is a
// candidate marker, including openers nested inside malformed outer markers,
// whose truncated bodies are suppressed rather than reported. A macro
// reference is reported only when the marker body exactly matches a known
// symbol (a declared macro name or a reserved runtime name); any other body,
// including malformed markers, is suppressed so no arbitrary value substring
// can reach the DTO. An environment reference is reported only when its name
// fully matches [A-Za-z_][A-Za-z0-9_]*. Order and duplicates follow first
// occurrence.
//
// The scan is monotonic and linear in len(value): each marker body is walked
// once to its first closing brace or nested opener, and the cursor never
// moves backward, so no suffix is searched repeatedly for a delimiter.
func macroMetadataReferences(value string, knownNames map[string]bool) (references, envReferences []string) {
	references = make([]string, 0)
	envReferences = make([]string, 0)
	seenMacro := make(map[string]bool)
	seenEnv := make(map[string]bool)
	for offset := 0; offset < len(value); {
		rel := strings.Index(value[offset:], "${")
		if rel < 0 {
			break
		}
		body := offset + rel + len("${")
		// Walk the marker body to the first closing brace or nested opener.
		// A nested opener leaves the outer marker malformed: re-enter at the
		// inner "${" so its body is validated on the next pass.
		offset = macroMetadataMarkerEnd(value, body)
		if offset == len(value) {
			// Unclosed body with no nested opener: no later marker exists.
			break
		}
		if value[offset] == '$' {
			continue
		}
		name := value[body:offset]
		offset++
		if envName, ok := strings.CutPrefix(name, "env."); ok {
			if validEnvReferenceName(envName) {
				envReferences = appendMacroMetadataReference(envReferences, seenEnv, envName)
			}
			continue
		}
		if knownNames[name] {
			references = appendMacroMetadataReference(references, seenMacro, name)
		}
	}
	return references, envReferences
}

func appendMacroMetadataReference(references []string, seen map[string]bool, name string) []string {
	if seen[name] {
		return references
	}
	seen[name] = true
	return append(references, name)
}

// macroMetadataMarkerEnd finds a closing brace or a nested opener, or returns
// len(value) if the rest of the value contains neither.
func macroMetadataMarkerEnd(value string, offset int) int {
	for ; offset < len(value); offset++ {
		if value[offset] == '}' || strings.HasPrefix(value[offset:], "${") {
			break
		}
	}
	return offset
}

// validEnvReferenceName reports whether name fully matches the environment
// identifier syntax [A-Za-z_][A-Za-z0-9_]*.
func validEnvReferenceName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if !validEnvReferenceStart(c) && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func validEnvReferenceStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// macroMetadataPathFields is the fixed allowlist of configuration schema field
// names permitted as use-site path segments. Any mapping key outside this list
// is replaced by a positional segment, so no raw or arbitrary mapping key can
// reach the DTO or a log.
var macroMetadataPathFields = map[string]bool{
	// Root-level configuration fields.
	"apiKeys": true, "captureBuffer": true, "globalConcurrencyLimit": true,
	"globalTTL": true, "groups": true, "healthCheckTimeout": true,
	"helpagent": true, "hooks": true, "includeAliasesInList": true,
	"logLevel": true, "logTimeFormat": true, "logToStdout": true,
	"macros": true, "matrix": true, "maxRequestBodyMB": true,
	"metricsMaxInMemory": true, "models": true, "peers": true,
	"performance": true, "profiles": true, "routing": true,
	"security": true, "selectors": true, "sendLoadingState": true,
	"startPort": true, "store": true, "tailcat": true, "ui": true,
	"unloadTimeout": true, "upstream": true,
	// Model-level configuration fields.
	"cmd": true, "cmdStop": true, "proxy": true, "aliases": true,
	"env": true, "checkEndpoint": true, "ttl": true, "unlisted": true,
	"useModelName": true, "capacities": true, "evict_cost": true,
	"name": true, "description": true, "concurrencyLimit": true,
	"filters": true, "metadata": true, "timeouts": true,
	"disableKeepAlives": true, "compat": true, "capabilities": true,
	// Filter fields.
	"stripParams": true, "setParams": true, "setParamsByID": true,
	// Timeout fields.
	"connect": true, "keepalive": true, "responseHeader": true,
	"tlsHandshake": true, "expectContinue": true, "idleConn": true,
	// Capability fields.
	"in": true, "out": true, "tools": true, "reranker": true,
	"embeddings": true, "context": true,
}

const (
	macroMetadataMaxDepth     = 16
	macroMetadataMaxPathBytes = 256
	macroMetadataMaxUseSites  = 256
	macroMetadataMaxRefs      = 512
)

// macroMetadataScanState accumulates bounded use-site results. Any bound
// violation fails the entire scan; no partial result is ever returned.
type macroMetadataScanState struct {
	useSites []MacroMetadataUseSite
	refCount int
}

var errUnsupportedUseSiteNode = errors.New("unsupported use-site node")

func (s *macroMetadataScanState) addUseSite(scope, path string, references, envReferences []string) error {
	if len(path) > macroMetadataMaxPathBytes {
		return errors.New("use-site path limit exceeded")
	}
	if len(s.useSites) >= macroMetadataMaxUseSites {
		return errors.New("use-site count limit exceeded")
	}
	s.refCount += len(references) + len(envReferences)
	if s.refCount > macroMetadataMaxRefs {
		return errors.New("reference count limit exceeded")
	}
	s.useSites = append(s.useSites, MacroMetadataUseSite{
		Scope:         scope,
		Path:          path,
		References:    references,
		EnvReferences: envReferences,
	})
	return nil
}

// macroMetadataScanValue walks one configuration value and records a use site
// for every string scalar that references a known symbol. Mapping keys become
// path segments only when they match the fixed schema allowlist; every other
// key is replaced by a positional segment. Depth, path length, use-site count,
// and reference count are all bounded.
func macroMetadataScanValue(node *yaml.Node, scope string, knownNames map[string]bool, path string, depth int, state *macroMetadataScanState) error {
	if depth > macroMetadataMaxDepth {
		return errors.New("use-site scan depth limit exceeded")
	}
	if node.Anchor != "" {
		return errUnsupportedUseSiteNode
	}
	switch node.Kind {
	case yaml.ScalarNode:
		return macroMetadataScanScalar(node, scope, knownNames, path, state)
	case yaml.SequenceNode:
		return macroMetadataScanSequence(node, scope, knownNames, path, depth, state)
	case yaml.MappingNode:
		return macroMetadataScanMapping(node, scope, knownNames, path, depth, state)
	default:
		return errUnsupportedUseSiteNode
	}
}

func macroMetadataScanScalar(node *yaml.Node, scope string, knownNames map[string]bool, path string, state *macroMetadataScanState) error {
	if !macroMetadataUseSiteScalarTag(node.Tag) {
		return errUnsupportedUseSiteNode
	}
	if node.Tag != string(MacroTypeString) {
		return nil
	}
	references, envReferences := macroMetadataReferences(node.Value, knownNames)
	if len(references) == 0 && len(envReferences) == 0 {
		return nil
	}
	return state.addUseSite(scope, path, references, envReferences)
}

func macroMetadataScanSequence(node *yaml.Node, scope string, knownNames map[string]bool, path string, depth int, state *macroMetadataScanState) error {
	if node.Tag != "!!seq" {
		return errUnsupportedUseSiteNode
	}
	for i, child := range node.Content {
		childPath := path + "[" + strconv.Itoa(i) + "]"
		if err := macroMetadataScanValue(child, scope, knownNames, childPath, depth+1, state); err != nil {
			return err
		}
	}
	return nil
}

func macroMetadataScanMapping(node *yaml.Node, scope string, knownNames map[string]bool, path string, depth int, state *macroMetadataScanState) error {
	if node.Tag != "!!map" {
		return errUnsupportedUseSiteNode
	}
	if !macroMetadataEvenPairs(node) {
		return errors.New("ambiguous use-site mapping")
	}
	if err := validateMapping(node); err != nil {
		return err
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return errors.New("unsupported use-site mapping key")
		}
		childPath := macroMetadataChildPath(path, key.Value, i/2)
		if err := macroMetadataScanValue(value, scope, knownNames, childPath, depth+1, state); err != nil {
			return err
		}
	}
	return nil
}

func macroMetadataChildPath(path, key string, index int) string {
	if !macroMetadataPathFields[key] {
		return path + "[" + strconv.Itoa(index) + "]"
	}
	if path == "" {
		return key
	}
	return path + "." + key
}

// macroMetadataScanRoot walks the shared root configuration, skipping the
// models mapping and the macro declaration block. References are matched
// against global declarations and reserved runtime names only, so a root-level
// marker can never be attributed to a model-local macro.
func macroMetadataScanRoot(root *yaml.Node, knownNames map[string]bool, state *macroMetadataScanState) error {
	if !macroMetadataEvenPairs(root) {
		return errors.New("ambiguous configuration mapping")
	}
	if err := validateMapping(root); err != nil {
		return err
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return errors.New("unsupported use-site mapping key")
		}
		if key.Value == "models" || key.Value == "macros" {
			continue
		}
		childPath := macroMetadataChildPath("", key.Value, i/2)
		if err := macroMetadataScanValue(value, "global", knownNames, childPath, 1, state); err != nil {
			return err
		}
	}
	return nil
}

// macroMetadataScanModel walks the selected model configuration, skipping the
// model-local macro declaration block. References are matched against the
// effective global+local symbol set for this model.
func macroMetadataScanModel(model *yaml.Node, knownNames map[string]bool, state *macroMetadataScanState) error {
	if !macroMetadataEvenPairs(model) {
		return errors.New("ambiguous configuration mapping")
	}
	if err := validateMapping(model); err != nil {
		return err
	}
	for i := 0; i+1 < len(model.Content); i += 2 {
		key, value := model.Content[i], model.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return errors.New("unsupported use-site mapping key")
		}
		if key.Value == "macros" {
			continue
		}
		childPath := macroMetadataChildPath("", key.Value, i/2)
		if err := macroMetadataScanValue(value, "model", knownNames, childPath, 1, state); err != nil {
			return err
		}
	}
	return nil
}

// macroMetadataScanSetParamsByID scans the mapping KEYS of
// filters.setParamsByID for references. Upstream substitutes macros into these
// keys (the only mapping-key substitution in the schema), so the keys are
// scanned with the model's effective symbol set. The path identifies the key
// positionally; the raw key never appears in the DTO.
func macroMetadataScanSetParamsByID(model *yaml.Node, knownNames map[string]bool, state *macroMetadataScanState) error {
	filters, err := lookupMappingValue(model, "filters")
	if err != nil || filters == nil {
		return nil
	}
	paramsByID, err := lookupMappingValue(filters, "setParamsByID")
	if err != nil || paramsByID == nil {
		return nil
	}
	if paramsByID.Kind != yaml.MappingNode || paramsByID.Tag != "!!map" || paramsByID.Anchor != "" {
		return errUnsupportedUseSiteNode
	}
	if !macroMetadataEvenPairs(paramsByID) {
		return errors.New("ambiguous use-site mapping")
	}
	if err := validateMapping(paramsByID); err != nil {
		return err
	}
	for i := 0; i+1 < len(paramsByID.Content); i += 2 {
		key := paramsByID.Content[i]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return errors.New("unsupported use-site mapping key")
		}
		references, envReferences := macroMetadataReferences(key.Value, knownNames)
		if len(references) == 0 && len(envReferences) == 0 {
			continue
		}
		path := "filters.setParamsByID[" + strconv.Itoa(i/2) + "]"
		if err := state.addUseSite("model", path, references, envReferences); err != nil {
			return err
		}
	}
	return nil
}

// macroMetadataAttachUseSites attaches each scanned use site to the
// definition rows implied by its expansion scope. Root (global) sites were
// recognized against global declarations and reserved names only, so they
// attach to the same-name global declaration row even when the selected model
// shadows it: the shadowed global is visible but not effective for this model.
// Model sites attach to the effective row — the model-local override when a
// global is shadowed, otherwise the global declaration. Reserved runtime names
// carry no declaration row and never attach; an unrecognized scope attaches
// nothing. Each attached copy carries the site's full reference list, so the
// bound macroMetadataMaxRefs is enforced on the serialized per-definition
// output: References plus EnvReferences entries across all attached copies.
// Exceeding it fails the whole snapshot with a static error; nothing is
// truncated and no partial DTO is returned.
func macroMetadataAttachUseSites(definitions []MacroMetadataDefinition, useSites []MacroMetadataUseSite) error {
	indexByScope := macroMetadataDefinitionIndexes(definitions)
	attached := 0
	for _, site := range useSites {
		index, ok := indexByScope[MacroMetadataScope(site.Scope)]
		if !ok {
			continue
		}
		siteRefs := len(site.References) + len(site.EnvReferences)
		for _, reference := range site.References {
			i, ok := index[reference]
			if !ok {
				continue
			}
			attached += siteRefs
			if attached > macroMetadataMaxRefs {
				return errors.New("use-site reference limit exceeded")
			}
			definitions[i].UseSites = append(definitions[i].UseSites, site)
		}
	}
	return nil
}

func macroMetadataDefinitionIndexes(definitions []MacroMetadataDefinition) map[MacroMetadataScope]map[string]int {
	globalIndex := make(map[string]int, len(definitions))
	effectiveIndex := make(map[string]int, len(definitions))
	for i, definition := range definitions {
		if definition.Scope == MacroScopeGlobal {
			globalIndex[definition.Name] = i
		}
		if definition.EffectiveOrder != nil {
			effectiveIndex[definition.Name] = i
		}
	}
	return map[MacroMetadataScope]map[string]int{
		MacroScopeGlobal: globalIndex,
		MacroScopeModel:  effectiveIndex,
	}
}
