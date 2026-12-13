package benchmark

import (
	"errors"
	"strconv"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/modelconfig"
)

const (
	ExperimentProfileSchemaVersion = 1
	MaxExperimentAxes              = 4
	MaxExperimentAxisValues        = 8
	MaxExperimentPreviewRuns       = 16
	MaxExperimentPreviewRequests   = 64
)

// ExperimentSettings contains only benchmark request settings. Target identity
// is supplied when a run is requested; aliases are selectors, not immutable
// model-configuration identities.
type ExperimentSettings struct {
	Temperature       float64           `json:"temperature"`
	TopP              float64           `json:"top_p"`
	MaxOutput         int               `json:"max_output_tokens"`
	Repetitions       int               `json:"repetitions"`
	CacheState        CacheState        `json:"declared_cache_state"`
	TimeBudgetSeconds int               `json:"time_budget_seconds"`
	TokenBudget       int               `json:"max_output_token_budget"`
	Streaming         bool              `json:"streaming,omitempty"`
	WorkloadMode      WorkloadMode      `json:"workload_mode"`
	Retrieval         *RetrievalOptions `json:"retrieval,omitempty"`
	StressConsent     bool              `json:"stress_load_acknowledged,omitempty"`
}

// ExperimentAxis is one sweep variable. Values are decimal or closed-enum
// strings, interpreted according to Field and validated before preview rows
// are returned.
type ExperimentAxis struct {
	Field  string   `json:"field"`
	Values []string `json:"values"`
}

// ExperimentProfile is a versioned, immutable profile definition. Profile
// names identify this definition only; they do not attest to effective server
// configuration or model identity.
type ExperimentProfile struct {
	ID            string             `json:"id"`
	SchemaVersion int                `json:"schema_version"`
	Name          string             `json:"name"`
	Base          ExperimentSettings `json:"base"`
	// ServerSettings are typed requested configuration intent only. They are
	// never applied by preview or evidence that the server used these values.
	ServerSettings *modelconfig.CommandSettings `json:"requested_server_settings,omitempty"`
	Axes           []ExperimentAxis             `json:"axes,omitempty"`
	CartesianOptIn bool                         `json:"cartesian_opt_in,omitempty"`
}

type ExperimentPreviewRow struct {
	Assignments      []ExperimentAssignment `json:"assignments"`
	Settings         ExperimentSettings     `json:"requested_settings"`
	Requests         int                    `json:"planned_requests"`
	Tokens           int                    `json:"reserved_output_tokens"`
	TimeLimitSeconds int                    `json:"configured_time_limit_seconds"`
}

type ExperimentAssignment struct {
	Field string `json:"field"`
	Value string `json:"value"`
}

type ExperimentExclusion struct {
	Assignments []ExperimentAssignment `json:"assignments"`
	Reason      string                 `json:"reason"`
}

// ExperimentPreview is deterministic and contains requested values only.
// Effective runtime settings are intentionally not represented here.
type ExperimentPreview struct {
	ProfileID                       string                 `json:"profile_id"`
	ProfileSchemaVersion            int                    `json:"profile_schema_version"`
	Rows                            []ExperimentPreviewRow `json:"rows"`
	Excluded                        []ExperimentExclusion  `json:"excluded_combinations,omitempty"`
	PlannedRuns                     int                    `json:"planned_runs"`
	TotalPlannedRequests            int                    `json:"total_planned_requests"`
	ReservedOutputTokens            int                    `json:"reserved_output_tokens"`
	TotalConfiguredTimeLimitSeconds int                    `json:"total_configured_time_limit_seconds"`
	EffectiveConfigurationState     string                 `json:"effective_configuration_state"`
}

var experimentProfileRegistry = [...]ExperimentProfile{
	{
		ID: "standard-default-v1", SchemaVersion: ExperimentProfileSchemaVersion,
		Name: "Standard benchmark defaults",
		Base: ExperimentSettings{
			Temperature: 0, TopP: 1, MaxOutput: 64, Repetitions: 1,
			CacheState: CacheUnknown, TimeBudgetSeconds: int(MaxRunDuration / time.Second),
			TokenBudget: MaxTotalTokenBudget, WorkloadMode: WorkloadStandard,
		},
	},
	{
		ID: "retrieval-smoke-v1", SchemaVersion: ExperimentProfileSchemaVersion,
		Name: "Retrieval smoke profile",
		Base: ExperimentSettings{
			Temperature: 0, TopP: 1, MaxOutput: MaxOutputTokens, Repetitions: 1,
			CacheState: CacheUnknown, TimeBudgetSeconds: int(MaxRunDuration / time.Second),
			TokenBudget: MaxTotalTokenBudget, WorkloadMode: WorkloadRetrieval,
			Retrieval: &RetrievalOptions{Seed: 17, Corpus: "technical", TargetTokens: MinRetrievalTargetTokens, Position: 0.5},
		},
	},
}

// ExperimentProfiles returns defensive copies in stable registry order.
func ExperimentProfiles() []ExperimentProfile {
	profiles := make([]ExperimentProfile, 0, len(experimentProfileRegistry))
	for _, profile := range experimentProfileRegistry {
		profiles = append(profiles, cloneExperimentProfile(profile))
	}
	return profiles
}

// ExperimentProfileByID returns a defensive copy of a registered profile.
func ExperimentProfileByID(id string) (ExperimentProfile, bool) {
	for _, profile := range experimentProfileRegistry {
		if profile.ID == id {
			return cloneExperimentProfile(profile), true
		}
	}
	return ExperimentProfile{}, false
}

func cloneExperimentProfile(profile ExperimentProfile) ExperimentProfile {
	profile.Axes = append([]ExperimentAxis(nil), profile.Axes...)
	for i := range profile.Axes {
		profile.Axes[i].Values = append([]string(nil), profile.Axes[i].Values...)
	}
	if profile.Base.Retrieval != nil {
		retrieval := *profile.Base.Retrieval
		profile.Base.Retrieval = &retrieval
	}
	if profile.ServerSettings != nil {
		settings := *profile.ServerSettings
		profile.ServerSettings = &settings
		cloneExperimentSettingPointers(profile.ServerSettings)
	}
	return profile
}

func cloneExperimentSettingPointers(settings *modelconfig.CommandSettings) {
	cloneInt32 := func(value *int32) *int32 {
		if value == nil {
			return nil
		}
		cloned := *value
		return &cloned
	}
	cloneBool := func(value *bool) *bool {
		if value == nil {
			return nil
		}
		cloned := *value
		return &cloned
	}
	cloneString := func(value *string) *string {
		if value == nil {
			return nil
		}
		cloned := *value
		return &cloned
	}
	settings.ContextSize = cloneInt32(settings.ContextSize)
	settings.Fit = cloneBool(settings.Fit)
	settings.FitContext = cloneInt32(settings.FitContext)
	settings.FitTarget = cloneInt32(settings.FitTarget)
	settings.CacheRAM = cloneInt32(settings.CacheRAM)
	settings.Batch = cloneInt32(settings.Batch)
	settings.Ubatch = cloneInt32(settings.Ubatch)
	settings.Parallel = cloneInt32(settings.Parallel)
	settings.FlashAttn = cloneString(settings.FlashAttn)
	settings.CacheTypeK = cloneString(settings.CacheTypeK)
	settings.CacheTypeV = cloneString(settings.CacheTypeV)
	settings.GPUOffload = cloneString(settings.GPUOffload)
}

// PreviewExperimentProfile validates and expands a bounded matrix without
// creating a client, reading runtime diagnostics, or launching inference.
func PreviewExperimentProfile(profile ExperimentProfile) (ExperimentPreview, error) {
	if err := validateExperimentProfile(profile); err != nil {
		return ExperimentPreview{}, err
	}
	if err := validateExperimentSettings(profile.Base); err != nil {
		return ExperimentPreview{}, errors.New("invalid experiment base settings")
	}
	preview := ExperimentPreview{
		ProfileID: profile.ID, ProfileSchemaVersion: profile.SchemaVersion,
		Rows: make([]ExperimentPreviewRow, 0), Excluded: make([]ExperimentExclusion, 0),
		EffectiveConfigurationState: "unknown_not_observed",
	}
	candidates, err := experimentCandidates(profile)
	if err != nil {
		return ExperimentPreview{}, err
	}
	if len(candidates) > MaxExperimentPreviewRuns {
		return ExperimentPreview{}, errors.New("experiment matrix exceeds the run preview limit")
	}
	for _, candidate := range candidates {
		settings := profile.Base
		if settings.Retrieval != nil {
			retrieval := *settings.Retrieval
			settings.Retrieval = &retrieval
		}
		for _, assignment := range candidate.assignments {
			settings, err = applyExperimentValue(settings, assignment.Field, assignment.Value)
			if err != nil {
				break
			}
		}
		if err == nil {
			err = validateExperimentSettings(settings)
		}
		if err != nil {
			preview.Excluded = append(preview.Excluded, ExperimentExclusion{
				Assignments: candidate.assignments, Reason: "invalid requested settings",
			})
			continue
		}
		requests := plannedRequests(settings)
		tokens := requests * settings.MaxOutput
		if tokens > settings.TokenBudget {
			tokens = settings.TokenBudget
		}
		preview.Rows = append(preview.Rows, ExperimentPreviewRow{
			Assignments: candidate.assignments, Settings: settings,
			Requests: requests, Tokens: tokens, TimeLimitSeconds: settings.TimeBudgetSeconds,
		})
	}
	for _, row := range preview.Rows {
		preview.TotalPlannedRequests += row.Requests
		preview.ReservedOutputTokens += row.Tokens
		preview.TotalConfiguredTimeLimitSeconds += row.TimeLimitSeconds
	}
	if preview.TotalPlannedRequests > MaxExperimentPreviewRequests {
		return ExperimentPreview{}, errors.New("experiment matrix exceeds the request preview limit")
	}
	preview.PlannedRuns = len(preview.Rows)
	return preview, nil
}

type experimentCandidate struct {
	assignments []ExperimentAssignment
}

func validateExperimentProfile(profile ExperimentProfile) error {
	if !validExperimentID(profile.ID) || profile.SchemaVersion != ExperimentProfileSchemaVersion ||
		!validExperimentName(profile.Name) || len(profile.Axes) > MaxExperimentAxes {
		return errors.New("invalid experiment profile")
	}
	seen := make(map[string]bool, len(profile.Axes))
	for _, axis := range profile.Axes {
		if !validExperimentField(axis.Field) || seen[axis.Field] ||
			len(axis.Values) == 0 || len(axis.Values) > MaxExperimentAxisValues {
			return errors.New("invalid experiment axis")
		}
		seen[axis.Field] = true
	}
	if !profile.CartesianOptIn && len(profile.Axes) > MaxExperimentPreviewRuns {
		return errors.New("experiment matrix exceeds the run preview limit")
	}
	return nil
}

func experimentCandidates(profile ExperimentProfile) ([]experimentCandidate, error) {
	if len(profile.Axes) == 0 {
		return []experimentCandidate{{assignments: []ExperimentAssignment{}}}, nil
	}
	if !profile.CartesianOptIn {
		return independentExperimentCandidates(profile.Axes)
	}
	if !experimentProductWithinLimit(profile.Axes) {
		return nil, errors.New("experiment matrix exceeds the run preview limit")
	}
	return cartesianExperimentCandidates(profile.Axes), nil
}

func independentExperimentCandidates(axes []ExperimentAxis) ([]experimentCandidate, error) {
	candidates := make([]experimentCandidate, 0)
	for _, axis := range axes {
		for _, value := range axis.Values {
			candidates = append(candidates, experimentCandidate{
				assignments: []ExperimentAssignment{{Field: axis.Field, Value: value}},
			})
		}
	}
	if len(candidates) > MaxExperimentPreviewRuns {
		return nil, errors.New("experiment matrix exceeds the run preview limit")
	}
	return candidates, nil
}

func experimentProductWithinLimit(axes []ExperimentAxis) bool {
	product := 1
	for _, axis := range axes {
		if product > MaxExperimentPreviewRuns/len(axis.Values) {
			return false
		}
		product *= len(axis.Values)
	}
	return true
}

func cartesianExperimentCandidates(axes []ExperimentAxis) []experimentCandidate {
	candidates := make([]experimentCandidate, 0)
	var expand func(int, []ExperimentAssignment)
	expand = func(index int, selected []ExperimentAssignment) {
		if index == len(axes) {
			candidates = append(candidates, experimentCandidate{
				assignments: append([]ExperimentAssignment(nil), selected...),
			})
			return
		}
		axis := axes[index]
		for _, value := range axis.Values {
			expand(index+1, append(selected, ExperimentAssignment{Field: axis.Field, Value: value}))
		}
	}
	expand(0, nil)
	return candidates
}

func applyExperimentValue(base ExperimentSettings, field, value string) (ExperimentSettings, error) {
	switch field {
	case "temperature":
		parsed, err := strconv.ParseFloat(value, 64)
		base.Temperature = parsed
		return base, err
	case "top_p":
		parsed, err := strconv.ParseFloat(value, 64)
		base.TopP = parsed
		return base, err
	case "max_output_tokens":
		parsed, err := strconv.Atoi(value)
		base.MaxOutput = parsed
		return base, err
	case "repetitions":
		parsed, err := strconv.Atoi(value)
		base.Repetitions = parsed
		return base, err
	case "time_budget_seconds":
		parsed, err := strconv.ParseInt(value, 10, 64)
		maxInt := int64(^uint(0) >> 1)
		if err == nil && (parsed < 1 || parsed > int64(MaxRunDuration/time.Second) || parsed > maxInt) {
			return base, errors.New("time budget outside supported range")
		}
		base.TimeBudgetSeconds = int(parsed)
		return base, err
	case "token_budget":
		parsed, err := strconv.Atoi(value)
		base.TokenBudget = parsed
		return base, err
	case "workload_mode":
		return applyExperimentWorkloadMode(base, value)
	case "cache_state":
		base.CacheState = CacheState(value)
	case "streaming":
		parsed, err := strconv.ParseBool(value)
		base.Streaming = parsed
		return base, err
	case "retrieval_seed":
	case "retrieval_corpus":
	case "retrieval_target_tokens":
	case "retrieval_position":
		return applyExperimentRetrievalValue(base, field, value)
	default:
		return base, errors.New("unsupported experiment field")
	}
	return base, nil
}

func applyExperimentWorkloadMode(base ExperimentSettings, value string) (ExperimentSettings, error) {
	base.WorkloadMode = WorkloadMode(value)
	base.StressConsent = base.WorkloadMode == WorkloadStress
	if base.WorkloadMode == WorkloadStress {
		base.Repetitions = StressRepetitions
	}
	if base.WorkloadMode == WorkloadCacheSequence {
		base.Repetitions = CacheSequenceRepetitions
	}
	if base.WorkloadMode == WorkloadRetrieval {
		if base.Retrieval == nil {
			base.Retrieval = defaultExperimentRetrieval()
		}
	} else {
		base.Retrieval = nil
	}
	return base, nil
}

func applyExperimentRetrievalValue(base ExperimentSettings, field, value string) (ExperimentSettings, error) {
	if base.Retrieval == nil {
		base.Retrieval = defaultExperimentRetrieval()
	}
	switch field {
	case "retrieval_seed":
		parsed, err := strconv.ParseInt(value, 10, 64)
		base.Retrieval.Seed = parsed
		return base, err
	case "retrieval_corpus":
		base.Retrieval.Corpus = value
	case "retrieval_target_tokens":
		parsed, err := strconv.Atoi(value)
		base.Retrieval.TargetTokens = parsed
		return base, err
	case "retrieval_position":
		parsed, err := strconv.ParseFloat(value, 64)
		base.Retrieval.Position = parsed
		return base, err
	}
	return base, errors.New("unsupported retrieval experiment field")
}

func defaultExperimentRetrieval() *RetrievalOptions {
	return &RetrievalOptions{Seed: 17, Corpus: "technical", TargetTokens: MinRetrievalTargetTokens, Position: 0.5}
}

func validateExperimentSettings(settings ExperimentSettings) error {
	config := RequestedConfiguration{
		Backend: "preview-target", Model: "preview-model",
		Temperature: settings.Temperature, TopP: settings.TopP, MaxOutput: settings.MaxOutput,
		Reasoning: "per_workload", CacheState: settings.CacheState, CacheEvidence: "declared_unverified",
		Repetitions: settings.Repetitions, Concurrency: RequiredConcurrency,
		TimeBudget: (time.Duration(settings.TimeBudgetSeconds) * time.Second).String(), TokenBudget: settings.TokenBudget,
		Streaming: settings.Streaming, WorkloadMode: settings.WorkloadMode,
		Retrieval: settings.Retrieval, StressAcknowledged: settings.StressConsent,
	}
	return config.Validate()
}

func plannedRequests(settings ExperimentSettings) int {
	mode := settings.WorkloadMode
	if mode == WorkloadStress {
		return StressRepetitions
	}
	if mode == WorkloadCacheSequence {
		return CacheSequenceRepetitions
	}
	specs := workloadsForMode(mode)
	perRepetition := len(specs)
	if mode == WorkloadStandard {
		perRepetition++
	}
	return perRepetition * settings.Repetitions
}

func validExperimentField(field string) bool {
	switch field {
	case "temperature", "top_p", "max_output_tokens", "repetitions",
		"time_budget_seconds", "token_budget", "workload_mode", "cache_state",
		"streaming", "retrieval_seed", "retrieval_corpus",
		"retrieval_target_tokens", "retrieval_position":
		return true
	default:
		return false
	}
}

func validExperimentID(id string) bool {
	if len(id) < 1 || len(id) > 64 {
		return false
	}
	for i, c := range id {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || (i > 0 && c == '-')) {
			return false
		}
	}
	return true
}

func validExperimentName(name string) bool {
	return len(name) > 0 && len(name) <= 96
}
