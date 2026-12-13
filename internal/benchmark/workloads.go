package benchmark

// WorkloadMode identifies the bounded benchmark workload family.
type WorkloadMode string

const (
	WorkloadStandard      WorkloadMode = "standard"
	WorkloadRetrieval     WorkloadMode = "retrieval"
	WorkloadGeneration    WorkloadMode = "generation"
	WorkloadStress        WorkloadMode = "stress"
	WorkloadCacheSequence WorkloadMode = "cache-sequence"
	WorkloadVision        WorkloadMode = "vision"
)

var workloadModeInventory = [...]WorkloadMode{
	WorkloadStandard, WorkloadRetrieval, WorkloadGeneration, WorkloadStress, WorkloadCacheSequence, WorkloadVision,
}

// WorkloadModes returns a defensive copy of the supported workload modes in
// stable order.
func WorkloadModes() []WorkloadMode {
	modes := make([]WorkloadMode, len(workloadModeInventory))
	copy(modes, workloadModeInventory[:])
	return modes
}

func validWorkloadMode(mode WorkloadMode) bool {
	for _, candidate := range workloadModeInventory {
		if mode == candidate {
			return true
		}
	}
	return false
}

// WorkloadRequirements declares the runtime features a workload uses. These
// are declarations only; callers must not infer support from missing evidence.
type WorkloadRequirements struct {
	ToolRoundTrip   bool
	Vision          bool
	ReasoningEffort string
}

// RetrievalParameterSchema bounds all operator-controlled retrieval inputs.
// Fixed-size corpus choices keep the registry immutable and independently
// inspectable without exposing slices backed by package state.
type RetrievalParameterSchema struct {
	SeedMin            int64
	SeedMax            int64
	CorpusStyles       [4]string
	TargetTokensMin    int
	TargetTokensMax    int
	PositionMin        float64
	PositionMax        float64
	MaxRequestBytesMax int
}

// WorkloadDescriptor is the stable, typed identity of a standard benchmark
// workload. Prompts and expected responses are deliberately not exposed.
type WorkloadDescriptor struct {
	Mode                 WorkloadMode
	Name                 string
	Category             string
	Version              string
	WorkloadRequirements WorkloadRequirements
	RetrievalParameters  RetrievalParameterSchema
	ValidatorKinds       [2]ValidatorKind
	ValidatorCount       int
}

// workloadRegistry contains every fixed workload identity in stable report
// order. Prompt material remains transient and is never part of descriptors.
var workloadRegistry = [...]WorkloadDescriptor{
	{Mode: WorkloadStandard, Name: "tool_round_trip", Category: "tool_behavior", Version: WorkloadVersion,
		WorkloadRequirements: WorkloadRequirements{ToolRoundTrip: true},
		ValidatorKinds:       [2]ValidatorKind{ValidatorToolCall, ValidatorExactString}, ValidatorCount: 2},
	{Mode: WorkloadStandard, Name: "reasoning_control_low", Category: "reasoning_control", Version: WorkloadVersion,
		WorkloadRequirements: WorkloadRequirements{ReasoningEffort: "low"},
		ValidatorKinds:       [2]ValidatorKind{ValidatorExactString}, ValidatorCount: 1},
	{Mode: WorkloadStandard, Name: "reasoning_control_high", Category: "reasoning_control", Version: WorkloadVersion,
		WorkloadRequirements: WorkloadRequirements{ReasoningEffort: "high"},
		ValidatorKinds:       [2]ValidatorKind{ValidatorExactString}, ValidatorCount: 1},
	{Mode: WorkloadStandard, Name: "literal_closing_tag", Category: "literal_text", Version: WorkloadVersion,
		ValidatorKinds: [2]ValidatorKind{ValidatorExactString}, ValidatorCount: 1},
	{Mode: WorkloadStandard, Name: "system_defaults", Category: "system_default", Version: WorkloadVersion,
		ValidatorKinds: [2]ValidatorKind{ValidatorExactString}, ValidatorCount: 1},
	{Mode: WorkloadStandard, Name: "fenced_examples", Category: "fenced_example", Version: WorkloadVersion,
		ValidatorKinds: [2]ValidatorKind{ValidatorExactString}, ValidatorCount: 1},
	{Mode: WorkloadRetrieval, Name: retrievalWorkloadName, Category: retrievalWorkloadCategory, Version: RetrievalWorkloadVersion,
		RetrievalParameters: RetrievalParameterSchema{
			SeedMin: 0, SeedMax: 999999999,
			CorpusStyles:    [4]string{"repetitive", "technical", "code", "mixed"},
			TargetTokensMin: MinRetrievalTargetTokens, TargetTokensMax: MaxRetrievalTargetTokens,
			PositionMin: 0, PositionMax: 1, MaxRequestBytesMax: MaxRetrievalRequestBytes,
		}, ValidatorKinds: [2]ValidatorKind{ValidatorExactString}, ValidatorCount: 1},
	{Mode: WorkloadGeneration, Name: generationWorkloadName, Category: generationWorkloadCategory, Version: GenerationWorkloadVersion},
	{Mode: WorkloadStress, Name: stressWorkloadName, Category: stressWorkloadCategory, Version: StressWorkloadVersion},
	{Mode: WorkloadCacheSequence, Name: cacheSequenceWorkloadName, Category: cacheSequenceCategory, Version: CacheSequenceWorkloadVersion},
	{Mode: WorkloadVision, Name: VisionWorkloadName, Category: "deterministic_vision", Version: VisionWorkloadVersion,
		WorkloadRequirements: WorkloadRequirements{Vision: true},
		ValidatorKinds:       [2]ValidatorKind{ValidatorExactString}, ValidatorCount: 1},
}

// StandardWorkloadDescriptors returns a defensive copy of the standard
// workload registry in its fixed execution and reporting order.
func StandardWorkloadDescriptors() []WorkloadDescriptor {
	descriptors := make([]WorkloadDescriptor, 0, len(workloadRegistry))
	for _, descriptor := range workloadRegistry {
		if descriptor.Mode == WorkloadStandard {
			descriptors = append(descriptors, descriptor)
		}
	}
	return descriptors
}

// WorkloadDescriptorFor returns the descriptor for a standard workload name.
// The returned descriptor is a value copy and cannot mutate registry state.
func WorkloadDescriptorFor(name string) (WorkloadDescriptor, bool) {
	for _, descriptor := range workloadRegistry {
		if descriptor.Name == name {
			return descriptor, true
		}
	}
	return WorkloadDescriptor{}, false
}

func workloadsForMode(mode WorkloadMode) []WorkloadSpec {
	specs := make([]WorkloadSpec, 0, len(workloadRegistry))
	for _, descriptor := range workloadRegistry {
		if descriptor.Mode == mode {
			specs = append(specs, WorkloadSpec{Name: descriptor.Name, Category: descriptor.Category, Version: descriptor.Version, Reasoning: descriptor.WorkloadRequirements.ReasoningEffort})
		}
	}
	return specs
}

func standardWorkloadSpecs() []WorkloadSpec { return workloadsForMode(WorkloadStandard) }

// workloadPrompt holds transient prompt and validation data. It is not
// exported or persisted in benchmark reports.
type workloadPrompt struct {
	SystemPrompt string
	UserPrompt   string
	Expected     string
}

var standardWorkloadPrompts = map[string]workloadPrompt{
	"tool_round_trip": {
		UserPrompt: `Call the benchmark_echo tool with message "TOOL_ROUND_TRIP_OK", then return its result exactly.`,
		Expected:   "TOOL_ROUND_TRIP_OK",
	},
	"reasoning_control_low": {
		UserPrompt: "Return exactly REASONING_CONTROL_OK and nothing else.",
		Expected:   "REASONING_CONTROL_OK",
	},
	"reasoning_control_high": {
		UserPrompt: "Return exactly REASONING_CONTROL_OK and nothing else.",
		Expected:   "REASONING_CONTROL_OK",
	},
	"literal_closing_tag": {
		UserPrompt: `Return exactly the literal text "</think>" and nothing else.`,
		Expected:   "</think>",
	},
	"system_defaults": {
		UserPrompt: "Return exactly SYSTEM_DEFAULTS_OK and nothing else.",
		Expected:   "SYSTEM_DEFAULTS_OK",
	},
	"fenced_examples": {
		UserPrompt: "Count the numbered examples in this fenced block. Return only the number.\n\n```text\n1. alpha\n2. beta\n```",
		Expected:   "2",
	},
}

// syntheticWorkload is the legacy internal execution view used by the runner.
// Its identity comes from the registry; prompt material remains transient.
type syntheticWorkload struct {
	Name            string
	Category        string
	Version         string
	SystemPrompt    string
	UserPrompt      string
	Expected        string
	ReasoningEffort string
	ToolRoundTrip   bool
	ValidatorKinds  [2]ValidatorKind
	ValidatorCount  int
}

func buildSyntheticWorkloads() []syntheticWorkload {
	workloads := make([]syntheticWorkload, 0, len(workloadRegistry))
	for _, descriptor := range workloadRegistry {
		if descriptor.Mode != WorkloadStandard {
			continue
		}
		prompt, ok := standardWorkloadPrompts[descriptor.Name]
		if !ok {
			// Registry and prompt table are static package data. A missing
			// prompt is detected by registry tests rather than silently
			// generating an invalid workload.
			continue
		}
		workloads = append(workloads, syntheticWorkload{
			Name:            descriptor.Name,
			Category:        descriptor.Category,
			Version:         descriptor.Version,
			SystemPrompt:    prompt.SystemPrompt,
			UserPrompt:      prompt.UserPrompt,
			Expected:        prompt.Expected,
			ReasoningEffort: descriptor.WorkloadRequirements.ReasoningEffort,
			ToolRoundTrip:   descriptor.WorkloadRequirements.ToolRoundTrip,
			ValidatorKinds:  descriptor.ValidatorKinds,
			ValidatorCount:  descriptor.ValidatorCount,
		})
	}
	return workloads
}

// syntheticWorkloads is the runner's derived compatibility view. Do not edit
// it directly; change the identity registry or transient prompt table.
var syntheticWorkloads = buildSyntheticWorkloads()
