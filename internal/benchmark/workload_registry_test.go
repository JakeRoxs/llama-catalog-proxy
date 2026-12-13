package benchmark

import (
	"encoding/json"
	"reflect"
	"testing"
)

// expectedWorkloads is the authoritative inventory of the standard workload
// suite. It is duplicated here on purpose so the registry cannot silently
// drift from the identities that run reports and comparisons match on.
var expectedWorkloads = []WorkloadDescriptor{
	{Name: "tool_round_trip", Mode: WorkloadStandard, Category: "tool_behavior", Version: "1",
		WorkloadRequirements: WorkloadRequirements{ToolRoundTrip: true},
		ValidatorKinds:       [2]ValidatorKind{ValidatorToolCall, ValidatorExactString}, ValidatorCount: 2},
	{Name: "reasoning_control_low", Mode: WorkloadStandard, Category: "reasoning_control", Version: "1",
		WorkloadRequirements: WorkloadRequirements{ReasoningEffort: "low"},
		ValidatorKinds:       [2]ValidatorKind{ValidatorExactString}, ValidatorCount: 1},
	{Name: "reasoning_control_high", Mode: WorkloadStandard, Category: "reasoning_control", Version: "1",
		WorkloadRequirements: WorkloadRequirements{ReasoningEffort: "high"},
		ValidatorKinds:       [2]ValidatorKind{ValidatorExactString}, ValidatorCount: 1},
	{Name: "literal_closing_tag", Mode: WorkloadStandard, Category: "literal_text", Version: "1",
		ValidatorKinds: [2]ValidatorKind{ValidatorExactString}, ValidatorCount: 1},
	{Name: "system_defaults", Mode: WorkloadStandard, Category: "system_default", Version: "1",
		ValidatorKinds: [2]ValidatorKind{ValidatorExactString}, ValidatorCount: 1},
	{Name: "fenced_examples", Mode: WorkloadStandard, Category: "fenced_example", Version: "1",
		ValidatorKinds: [2]ValidatorKind{ValidatorExactString}, ValidatorCount: 1},
}

func TestStandardWorkloadRegistryInventory(t *testing.T) {
	descriptors := StandardWorkloadDescriptors()
	if !reflect.DeepEqual(descriptors, expectedWorkloads) {
		t.Fatalf("registry inventory mismatch:\n got %+v\nwant %+v", descriptors, expectedWorkloads)
	}
	if len(descriptors) != 6 {
		t.Fatalf("registry has %d workloads, want 6", len(descriptors))
	}
}

func TestStandardWorkloadRegistryIsDeterministic(t *testing.T) {
	first := StandardWorkloadDescriptors()
	second := StandardWorkloadDescriptors()
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("registry returned different inventories across calls")
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("registry descriptor %d differs across calls: %+v != %+v", i, first[i], second[i])
		}
	}
}

func TestWorkloadDescriptorForReturnsDeepCopy(t *testing.T) {
	descriptor, ok := WorkloadDescriptorFor("tool_round_trip")
	if !ok {
		t.Fatal("WorkloadDescriptorFor did not find tool_round_trip")
	}
	if descriptor.Name != "tool_round_trip" {
		t.Fatalf("unexpected name: %q", descriptor.Name)
	}
	if !descriptor.WorkloadRequirements.ToolRoundTrip {
		t.Fatal("expected ToolRoundTrip requirement for tool_round_trip")
	}
	if descriptor.Mode != WorkloadStandard {
		t.Fatalf("expected mode standard, got %q", descriptor.Mode)
	}

	// Mutate the returned value; the registry must not change.
	descriptor.WorkloadRequirements.ToolRoundTrip = false
	descriptor.Name = "mutated"
	fresh, ok := WorkloadDescriptorFor("tool_round_trip")
	if !ok {
		t.Fatal("WorkloadDescriptorFor did not find tool_round_trip after mutation")
	}
	if !fresh.WorkloadRequirements.ToolRoundTrip || fresh.Name != "tool_round_trip" {
		t.Fatalf("registry was mutated: %+v", fresh)
	}
}

func TestWorkloadDescriptorForUnknownName(t *testing.T) {
	_, ok := WorkloadDescriptorFor("no_such_workload")
	if ok {
		t.Fatal("expected not found for unknown workload name")
	}
}

func TestWorkloadSpecsParityWithLegacySyntheticWorkloads(t *testing.T) {
	specs := standardWorkloadSpecs()
	want := []WorkloadSpec{
		{Name: "tool_round_trip", Category: "tool_behavior", Version: WorkloadVersion},
		{Name: "reasoning_control_low", Category: "reasoning_control", Version: WorkloadVersion, Reasoning: "low"},
		{Name: "reasoning_control_high", Category: "reasoning_control", Version: WorkloadVersion, Reasoning: "high"},
		{Name: "literal_closing_tag", Category: "literal_text", Version: WorkloadVersion},
		{Name: "system_defaults", Category: "system_default", Version: WorkloadVersion},
		{Name: "fenced_examples", Category: "fenced_example", Version: WorkloadVersion},
	}
	if !reflect.DeepEqual(specs, want) {
		t.Fatalf("workloadSpecs parity mismatch:\n got %+v\nwant %+v", specs, want)
	}
}

func TestWorkloadsForModeDerivesFromRegistry(t *testing.T) {
	for _, mode := range WorkloadModes() {
		specs := workloadsForMode(mode)
		if mode == WorkloadStandard {
			if !reflect.DeepEqual(specs, standardWorkloadSpecs()) {
				t.Fatalf("workloadsForMode(standard) != standardWorkloadSpecs():\n got %+v\nwant %+v", specs, standardWorkloadSpecs())
			}
			continue
		}
		if len(specs) != 1 {
			t.Fatalf("mode %s returned %d specs, want 1", mode, len(specs))
		}
		descriptor, ok := WorkloadDescriptorFor(specs[0].Name)
		if !ok {
			t.Fatalf("spec name %q not in registry", specs[0].Name)
		}
		if descriptor.Version != specs[0].Version {
			t.Fatalf("spec %q version %q != registry version %q", specs[0].Name, specs[0].Version, descriptor.Version)
		}
	}
}

func TestWorkloadModeInventoryIsComplete(t *testing.T) {
	want := []WorkloadMode{
		WorkloadStandard,
		WorkloadRetrieval,
		WorkloadGeneration,
		WorkloadStress,
		WorkloadCacheSequence,
		WorkloadVision,
	}
	modes := WorkloadModes()
	if !reflect.DeepEqual(modes, want) {
		t.Fatalf("WorkloadModes mismatch:\n got %+v\nwant %+v", modes, want)
	}
	modes[0] = WorkloadRetrieval
	if reflect.DeepEqual(WorkloadModes(), modes) {
		t.Fatal("mutating returned workload modes changed registry inventory")
	}
	for _, mode := range WorkloadModes() {
		if !validWorkloadMode(mode) {
			t.Fatalf("validWorkloadMode(%q) returned false", mode)
		}
	}
}

func TestRetrievalRegistryDeclaresValidatedParameterBounds(t *testing.T) {
	descriptor, ok := WorkloadDescriptorFor(retrievalWorkloadName)
	if !ok || descriptor.Mode != WorkloadRetrieval {
		t.Fatalf("retrieval descriptor missing or assigned to wrong mode: %+v", descriptor)
	}
	want := RetrievalParameterSchema{
		SeedMin: 0, SeedMax: 999999999,
		CorpusStyles:    [4]string{"repetitive", "technical", "code", "mixed"},
		TargetTokensMin: MinRetrievalTargetTokens, TargetTokensMax: MaxRetrievalTargetTokens,
		PositionMin: 0, PositionMax: 1, MaxRequestBytesMax: MaxRetrievalRequestBytes,
	}
	if descriptor.RetrievalParameters != want {
		t.Fatalf("retrieval schema = %+v, want %+v", descriptor.RetrievalParameters, want)
	}
	if descriptor.ValidatorCount != 1 || descriptor.ValidatorKinds[0] != ValidatorExactString {
		t.Fatalf("retrieval validator plan = %+v/%d", descriptor.ValidatorKinds, descriptor.ValidatorCount)
	}
	if _, ok := WorkloadDescriptorFor(generationWorkloadName); !ok {
		t.Fatal("generation registry identity missing")
	} else if generation, _ := WorkloadDescriptorFor(generationWorkloadName); generation.RetrievalParameters != (RetrievalParameterSchema{}) {
		t.Fatalf("generation workload unexpectedly declares retrieval parameters: %+v", generation.RetrievalParameters)
	}
}

func TestVisionRegistryDeclaresRequirementAndValidatorPlan(t *testing.T) {
	descriptor, ok := WorkloadDescriptorFor(VisionWorkloadName)
	if !ok || descriptor.Mode != WorkloadVision ||
		descriptor.Version != VisionWorkloadVersion ||
		!descriptor.WorkloadRequirements.Vision ||
		descriptor.ValidatorCount != 1 ||
		descriptor.ValidatorKinds[0] != ValidatorExactString {
		t.Fatalf("vision workload registry descriptor = %+v", descriptor)
	}
}

func TestStandardWorkloadPromptsAreInternallyConsistent(t *testing.T) {
	for _, expected := range expectedWorkloads {
		prompt, ok := standardWorkloadPrompts[expected.Name]
		if !ok {
			t.Fatalf("prompt missing for %s", expected.Name)
		}
		if prompt.UserPrompt == "" || prompt.Expected == "" {
			t.Fatalf("prompt incomplete for %s", expected.Name)
		}
	}
	if _, extra := standardWorkloadPrompts["unknown_workload"]; extra {
		t.Fatal("unexpected extra prompt entry")
	}
}

func TestWorkloadRegistryOrderStableAcrossDerivations(t *testing.T) {
	registry := []WorkloadDescriptor{
		{Name: "tool_round_trip", Mode: WorkloadStandard, Category: "tool_behavior", Version: "1", WorkloadRequirements: WorkloadRequirements{ToolRoundTrip: true}},
		{Name: "reasoning_control_low", Mode: WorkloadStandard, Category: "reasoning_control", Version: "1", WorkloadRequirements: WorkloadRequirements{ReasoningEffort: "low"}},
		{Name: "reasoning_control_high", Mode: WorkloadStandard, Category: "reasoning_control", Version: "1", WorkloadRequirements: WorkloadRequirements{ReasoningEffort: "high"}},
		{Name: "literal_closing_tag", Mode: WorkloadStandard, Category: "literal_text", Version: "1"},
		{Name: "system_defaults", Mode: WorkloadStandard, Category: "system_default", Version: "1"},
		{Name: "fenced_examples", Mode: WorkloadStandard, Category: "fenced_example", Version: "1"},
	}
	specs := standardWorkloadSpecs()
	if len(specs) != len(registry) {
		t.Fatalf("spec count %d != registry count %d", len(specs), len(registry))
	}
	for i, spec := range specs {
		if spec.Name != registry[i].Name {
			t.Fatalf("spec %d name %q != registry name %q", i, spec.Name, registry[i].Name)
		}
	}
}

func TestRunRecordSeparatesRequestedAndEffectiveWorkloads(t *testing.T) {
	record := comparisonRun("bench-00000000000000000000000000000001", 100, CorrectnessPassed, 0.5, 8000)
	record.RequestedWorkloads = requestedWorkloadSelection(record.Requested.workloadSpecs())
	record.Workloads[1].Skipped = &WorkloadSkipRecord{
		Reason: SkipReasonOperatorExcluded, Evidence: "operator excluded",
	}
	record.Workloads[1].Samples = []SampleResult{}
	record.OutputTokensReserved--
	record.EffectiveWorkloads = effectiveWorkloadSelection(record.Workloads)
	if err := record.Validate(); err != nil {
		t.Fatalf("run with explicit requested/effective selection rejected: %v", err)
	}
	if len(record.RequestedWorkloads) != 6 || len(record.EffectiveWorkloads) != 5 {
		t.Fatalf("selection sizes: requested=%d effective=%d, want 6/5",
			len(record.RequestedWorkloads), len(record.EffectiveWorkloads))
	}
	if record.EffectiveWorkloads[1].Name != "reasoning_control_high" {
		t.Fatalf("effective selection did not omit only skipped workload: %+v", record.EffectiveWorkloads)
	}

	record.EffectiveWorkloads[1].Name = "not_requested"
	if err := record.Validate(); err == nil {
		t.Fatal("invalid effective selection was accepted")
	}
}

func TestLegacyRunRecordMayOmitExplicitWorkloadSelections(t *testing.T) {
	record := comparisonRun("bench-00000000000000000000000000000001", 100, CorrectnessPassed, 0.5, 8000)
	if err := record.Validate(); err != nil {
		t.Fatalf("legacy run without selection fields rejected: %v", err)
	}
}

func TestAllSkippedRunPersistsEmptyEffectiveSelection(t *testing.T) {
	record := comparisonRun("bench-00000000000000000000000000000001", 100, CorrectnessPassed, 0.5, 8000)
	record.RequestedWorkloads = requestedWorkloadSelection(record.Requested.workloadSpecs())
	for i := range record.Workloads {
		record.Workloads[i].Skipped = &WorkloadSkipRecord{
			Reason: SkipReasonOperatorExcluded, Evidence: "operator excluded",
		}
		record.Workloads[i].Samples = []SampleResult{}
		record.OutputTokensReserved--
	}
	record.EffectiveWorkloads = effectiveWorkloadSelection(record.Workloads)
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal run: %v", err)
	}
	var decoded RunRecord
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal run: %v", err)
	}
	if decoded.EffectiveWorkloads == nil || len(decoded.EffectiveWorkloads) != 0 {
		t.Fatalf("empty effective selection not preserved: %#v", decoded.EffectiveWorkloads)
	}
	if err := decoded.Validate(); err != nil {
		t.Fatalf("round-tripped all-skipped run rejected: %v", err)
	}
}
