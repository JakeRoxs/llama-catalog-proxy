package benchmark

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"
)

type RunOptions struct {
	Client            *APIClient
	Backend           string
	Model             string
	Temperature       float64
	TopP              float64
	MaxOutput         int
	Repetitions       int
	CacheState        CacheState
	TimeBudget        time.Duration
	TokenBudget       int
	AllowInterference bool
	// WorkloadMode selects the bounded workload set. An empty value
	// normalizes to WorkloadStandard, preserving the pre-retrieval default.
	WorkloadMode WorkloadMode
	// Retrieval carries the bounded retrieval controls. It is required in
	// retrieval mode and rejected in standard mode.
	Retrieval *RetrievalOptions
	// AllowStressWorkload is an additional acknowledgement required for the
	// fixed repeated-generation stress profile.
	AllowStressWorkload bool
	// AllowUnknownVisionCapability is required because the supported diagnostics
	// API has no trustworthy runtime vision-capability signal.
	AllowUnknownVisionCapability bool
	// Streaming opts into bounded SSE completion parsing and timing. The default
	// remains the existing non-streaming request path.
	Streaming bool
	// WorkloadSkips carries operator-declared explicit skips for standard
	// mode. Each entry names a workload from the mode's spec set with a
	// reason from the closed set. The runner records declared skips verbatim
	// in the report; it never infers a skip from missing capability evidence.
	WorkloadSkips []WorkloadSkip
	// ToolChoice optionally overrides the standard tool-call choice for the
	// registered tool_round_trip workload. Empty preserves server defaults.
	ToolChoice ToolChoiceMode
}

// WorkloadSkip is an operator-declared skip instruction for one standard-mode
// workload. The runner records it verbatim as a WorkloadSkipRecord; the
// workload keeps its fixed registry identity and version from the expected
// spec and contributes zero samples, zero attempted requests, and zero
// reserved output tokens.
type WorkloadSkip struct {
	Workload string
	Reason   SkipReason
	// Evidence is required positive evidence text supporting the skip, bound
	// to 256 bytes of valid UTF-8. Validation rejects empty or unbounded
	// evidence; a reason without evidence is ambiguous and rejected.
	Evidence string
}

func Run(ctx context.Context, options RunOptions) (RunRecord, error) {
	config, err := requestedConfiguration(options)
	if err != nil {
		return RunRecord{}, err
	}
	if err := validateWorkloadSkips(config, options.WorkloadSkips); err != nil {
		return RunRecord{}, err
	}
	// The vision fixture is deterministic and local. Build it before any model
	// or network preflight so a generation failure surfaces as an actionable
	// error instead of collapsing into an empty workload list and a generic
	// invalid-report failure downstream.
	var visionFixture VisionFixture
	if config.workloadMode() == WorkloadVision {
		visionFixture, err = prepareVisionFixture()
		if err != nil {
			return RunRecord{}, err
		}
	}
	expectedChecks := expectedValidationChecks(config, options.WorkloadSkips)
	if options.TimeBudget == 0 {
		options.TimeBudget = MaxRunDuration
	}
	runCtx, cancel := context.WithTimeout(ctx, options.TimeBudget)
	defer cancel()
	modelBefore, err := options.Client.ObserveReadyModel(runCtx, options.Backend, options.Model)
	if err != nil {
		return RunRecord{}, fmt.Errorf("preflight failed: %w", err)
	}
	runID, err := newRunID()
	if err != nil {
		return RunRecord{}, errors.New("could not create benchmark run ID")
	}
	record := newRunRecord(runID, config, modelBefore)
	record.Validation = &ValidationSummary{ExpectedChecks: expectedChecks}
	workloads, partial := runWorkloads(runCtx, options.Client, config, &record, indexWorkloadSkips(options.WorkloadSkips), visionFixture)
	record.Workloads = workloads
	record.EffectiveWorkloads = effectiveWorkloadSelection(workloads)
	finalizeValidationSummary(&record)
	record.Status = determineRunStatus(runCtx, partial, len(workloads), config)
	if runCtx.Err() == nil {
		observePostflightModel(runCtx, options.Client, options.Backend, options.Model, &record)
	}
	record.CompletedAt = time.Now().UTC()
	if err := record.Validate(); err != nil {
		return RunRecord{}, fmt.Errorf("benchmark produced an invalid report: %w", err)
	}
	return record, nil
}

func requestedConfiguration(options RunOptions) (RequestedConfiguration, error) {
	if err := validateRunRequest(options); err != nil {
		return RequestedConfiguration{}, err
	}
	if options.TimeBudget == 0 {
		options.TimeBudget = MaxRunDuration
	}
	if options.TokenBudget == 0 {
		options.TokenBudget = MaxTotalTokenBudget
	}
	config := defaultRequestedConfiguration(options)
	mode, err := normalizeWorkloadMode(options.WorkloadMode)
	if err != nil {
		return RequestedConfiguration{}, err
	}
	config.WorkloadMode = mode
	config.StressAcknowledged = options.AllowStressWorkload
	config.VisionUnknownAcknowledged = options.AllowUnknownVisionCapability
	config.Streaming = options.Streaming
	config.ToolChoice = options.ToolChoice
	if err := applyWorkloadModeConstraints(&config, options, mode); err != nil {
		return RequestedConfiguration{}, err
	}
	if err := validateRequestedConfiguration(config); err != nil {
		return RequestedConfiguration{}, err
	}
	return config, nil
}

// validateRunRequest rejects a run request that lacks the shared preconditions:
// explicit interference consent and a diagnostics client.
func validateRunRequest(options RunOptions) error {
	if !options.AllowInterference {
		return errors.New("live benchmark requires --allow-active-inference-interference")
	}
	if options.Client == nil {
		return errors.New("benchmark diagnostics client is required")
	}
	return nil
}

// defaultRequestedConfiguration builds the base configuration with fixed
// fields and budget defaults.
func defaultRequestedConfiguration(options RunOptions) RequestedConfiguration {
	config := RequestedConfiguration{
		Backend:       options.Backend,
		Model:         options.Model,
		Temperature:   options.Temperature,
		TopP:          options.TopP,
		MaxOutput:     options.MaxOutput,
		Reasoning:     "per_workload",
		CacheState:    options.CacheState,
		CacheEvidence: "declared_unverified",
		Repetitions:   options.Repetitions,
		Concurrency:   RequiredConcurrency,
		TimeBudget:    options.TimeBudget.String(),
		TokenBudget:   options.TokenBudget,
	}
	if config.MaxOutput == 0 {
		config.MaxOutput = 64
	}
	if config.Repetitions == 0 {
		config.Repetitions = 1
	}
	if config.CacheState == "" {
		config.CacheState = CacheUnknown
	}
	return config
}

// applyWorkloadModeConstraints enforces the mode-specific workload settings:
// retrieval settings are only valid in retrieval mode, stress acknowledgements
// only in stress mode, and fixed modes pin their repetition counts.
func applyWorkloadModeConstraints(config *RequestedConfiguration, options RunOptions, mode WorkloadMode) error {
	if mode == WorkloadRetrieval {
		if options.Retrieval == nil {
			return errRetrievalSettingsRequired
		}
		settings := *options.Retrieval
		if err := settings.validate(); err != nil {
			return err
		}
		config.Retrieval = &settings
	} else if options.Retrieval != nil {
		return errors.New("retrieval settings are only valid in retrieval mode")
	}
	if err := validateStressAcknowledgement(config, options, mode); err != nil {
		return err
	}
	if mode == WorkloadCacheSequence && options.Repetitions != CacheSequenceRepetitions {
		return fmt.Errorf("cache sequence uses exactly %d repetitions", CacheSequenceRepetitions)
	}
	if mode == WorkloadVision {
		if err := applyVisionModeConstraints(config, options); err != nil {
			return err
		}
	} else if options.AllowUnknownVisionCapability {
		return errors.New("unknown vision capability acknowledgement is only valid in vision mode")
	}
	return validateToolChoiceMode(options.ToolChoice, mode)
}

func applyVisionModeConstraints(config *RequestedConfiguration, options RunOptions) error {
	if !options.AllowUnknownVisionCapability {
		return errors.New("vision workload requires explicit acknowledgement that capability is unknown")
	}
	if config.Repetitions != 1 {
		return errors.New("vision workload uses exactly one repetition")
	}
	if options.AllowStressWorkload || options.Streaming {
		return errors.New("vision workload does not support stress acknowledgement or streaming")
	}
	if options.MaxOutput == 0 {
		config.MaxOutput = MaxVisionOutputTokens
	}
	if config.MaxOutput > MaxVisionOutputTokens {
		return fmt.Errorf("vision workload output limit must not exceed %d tokens", MaxVisionOutputTokens)
	}
	return nil
}

func validateToolChoiceMode(choice ToolChoiceMode, mode WorkloadMode) error {
	if !validToolChoiceMode(choice) {
		return errors.New("invalid tool choice")
	}
	if choice != "" && mode != WorkloadStandard {
		return errors.New("tool choice is only supported in standard workload mode")
	}
	return nil
}

// validateStressAcknowledgement enforces the stress workload gate: stress mode
// requires explicit acknowledgement and exactly StressRepetitions; the
// acknowledgement is invalid anywhere else.
func validateStressAcknowledgement(config *RequestedConfiguration, options RunOptions, mode WorkloadMode) error {
	if mode == WorkloadStress {
		if !options.AllowStressWorkload {
			return errors.New("stress workload requires explicit stress-load acknowledgement")
		}
		if options.Repetitions != StressRepetitions {
			return fmt.Errorf("stress workload uses exactly %d repetitions", StressRepetitions)
		}
		return nil
	}
	if options.AllowStressWorkload {
		return errors.New("stress-load acknowledgement is only valid in stress mode")
	}
	return nil
}

func validateRequestedConfiguration(config RequestedConfiguration) error {
	return config.Validate()
}

// validateWorkloadSkips checks operator-declared skips before the run starts,
// ahead of any preflight or inference request. Each skip must name a workload
// from the mode's spec set, carry a valid closed-set reason, and carry bounded
// evidence. Skips are only valid in standard mode; a nonempty declaration in
// any other mode is rejected rather than silently ignored.
func validateWorkloadSkips(config RequestedConfiguration, skips []WorkloadSkip) error {
	if len(skips) == 0 {
		return nil
	}
	if config.workloadMode() != WorkloadStandard {
		return errors.New("workload skips are only valid in standard mode")
	}
	specs := config.workloadSpecs()
	seen := make(map[string]bool, len(skips))
	for _, skip := range skips {
		if err := validateWorkloadSkip(skip, specs, seen); err != nil {
			return err
		}
		seen[skip.Workload] = true
	}
	return nil
}

// validateWorkloadSkip checks one declared skip: its fields, duplicate
// detection, and membership in the mode's workload set.
func validateWorkloadSkip(skip WorkloadSkip, specs []WorkloadSpec, seen map[string]bool) error {
	if skip.Workload == "" || !validSkipReason(skip.Reason) || skip.Evidence == "" ||
		len(skip.Evidence) > MaxWorkloadSkipEvidenceBytes || !utf8.ValidString(skip.Evidence) {
		return errors.New("invalid workload skip")
	}
	if seen[skip.Workload] {
		return errors.New("duplicate workload skip")
	}
	for _, spec := range specs {
		if skip.Workload == spec.Name {
			return nil
		}
	}
	return errors.New("workload skip names an unknown workload")
}

func runSample(ctx context.Context, client *APIClient, workload syntheticWorkload, config RequestedConfiguration, iteration int, record *RunRecord) (SampleResult, bool) {
	started := time.Now()
	sample, messages := newSampleAndMessages(workload, iteration)
	sample.InputDigest = workloadInputDigest(messages)
	runner := &sampleRequestRunner{
		client:   client,
		workload: workload,
		config:   config,
		record:   record,
		sample:   &sample,
	}
	first, failed, exhausted := sendRequest(ctx, runner, messages, workload.ToolRoundTrip)
	if failed || exhausted {
		setSampleFailure(&sample, ctx)
		finalizeSample(&sample, started, ctx, client, config)
		return sample, exhausted
	}
	if workload.ToolRoundTrip {
		exhausted = runToolRoundTrip(ctx, runner, &sample, messages, first, workload)
	} else {
		kind := ValidatorExactString
		if workload.ValidatorCount > 0 {
			kind = workload.ValidatorKinds[0]
		}
		recordValidationOutcome(&sample, EvaluateWorkloadValidator(
			ValidatorSpec{Kind: kind, Exact: workload.Expected}, first.Content, first.ToolCalls,
		))
	}
	finalizeSample(&sample, started, ctx, client, config)
	return sample, exhausted
}

// newSampleAndMessages constructs a fresh SampleResult and the initial chat
// message sequence for a workload. It preserves the system prompt when present.
func newSampleAndMessages(workload syntheticWorkload, iteration int) (SampleResult, []chatMessage) {
	sample := SampleResult{
		Iteration:                iteration,
		Status:                   SampleCompleted,
		Correctness:              CorrectnessNotEvaluated,
		Requests:                 make([]RequestMeasurement, 0, 2),
		ValidationChecksExpected: workload.ValidatorCount,
	}
	messages := make([]chatMessage, 0, 4)
	if workload.SystemPrompt != "" {
		messages = append(messages, chatMessage{Role: "system", Content: workload.SystemPrompt})
	}
	messages = append(messages, chatMessage{Role: "user", Content: workload.UserPrompt})
	return sample, messages
}

// runToolRoundTrip executes the assistant tool call and the subsequent tool
// response request. It returns whether the sample's token budget was exhausted.
func runToolRoundTrip(ctx context.Context, runner *sampleRequestRunner, sample *SampleResult, messages []chatMessage, first chatResult, workload syntheticWorkload) bool {
	toolOutcome := EvaluateWorkloadValidator(ValidatorSpec{
		Kind: ValidatorToolCall, ToolName: "benchmark_echo",
		ToolArguments: []ToolArgumentExpectation{{Name: "message", Value: "TOOL_ROUND_TRIP_OK"}},
	}, "", first.ToolCalls)
	recordValidationOutcome(sample, toolOutcome)
	if toolOutcome.Status != CorrectnessPassed {
		return false
	}
	toolOutput := "TOOL_ROUND_TRIP_OK"
	messages = append(messages, chatMessage{Role: "assistant", ToolCalls: first.ToolCalls})
	messages = append(messages, chatMessage{Role: "tool", ToolCallID: first.ToolCalls[0].ID, Content: toolOutput})
	second, secondFailed, secondExhausted := sendRequest(ctx, runner, messages, false)
	if secondFailed || secondExhausted {
		setSampleFailure(sample, ctx)
		return secondExhausted
	}
	recordValidationOutcome(sample, EvaluateWorkloadValidator(
		ValidatorSpec{Kind: workload.ValidatorKinds[1], Exact: workload.Expected},
		second.Content, second.ToolCalls,
	))
	return false
}

// finalizeSample stamps the sample duration, attaches proxy observations for
// every recorded request, and sets the request count.
func finalizeSample(sample *SampleResult, started time.Time, ctx context.Context, client *APIClient, config RequestedConfiguration) {
	sample.DurationMS = floatPointer(float64(time.Since(started)) / float64(time.Millisecond))
	for i := range sample.Requests {
		client.attachObservation(ctx, &sample.Requests[i], config.Backend)
	}
	sample.RequestCount = len(sample.Requests)
}

// recordTextCorrectness normalizes a trimmed response against the expected text.
// On a match it marks the sample CorrectnessPassed. On a mismatch it marks
// CorrectnessFailed and sets ErrorClass only when a nonempty mismatch error class
// is passed; a plain mismatch leaves ErrorClass unchanged. This consolidates the
// previously duplicated correctness branch across the tool-round-trip and normal
// expected-content success paths.
func recordTextCorrectness(sample *SampleResult, content, expected, mismatchErrorClass string) {
	outcome := EvaluateWorkloadValidator(
		ValidatorSpec{Kind: ValidatorExactString, Exact: expected}, content, nil,
	)
	if outcome.Status == CorrectnessFailed && mismatchErrorClass != "" {
		outcome.ErrorClass = mismatchErrorClass
	}
	recordValidationOutcome(sample, outcome)
}

// toolRoundTripOutput validates that exactly one tool call was made and that its
// benchmark_echo payload matches the expected tool message. It returns the echoed
// message and whether the round trip is valid. A non-single tool call or a
// malformed/incorrect payload is treated as one invalid round trip; toolMessage is
// only invoked when exactly one call is present, matching the prior short-circuit.
func toolRoundTripOutput(toolCalls []toolCall, expectedToolMessage string) (string, bool) {
	if len(toolCalls) != 1 {
		return "", false
	}
	return toolMessage(toolCalls[0], expectedToolMessage)
}

// newRunRecord constructs the base RunRecord with metadata, the pre-flight model
// observation, and the standard limitations list. Retrieval mode adds the
// unknown-token-count limitation because no tokenizer route is available.
func newRunRecord(runID string, config RequestedConfiguration, modelBefore *ModelObservation) RunRecord {
	limitations := []string{
		"active inference state is not exposed and cannot be verified",
		"model lifecycle is observed before and after the run only; lifecycle at each inference request is unknown",
		"applied sampling and draft configuration is not exposed by the diagnostics API",
		"cache state is declared by the operator and is not independently verified",
		"per-round draft acceptance is unsupported; available activity evidence is aggregate",
		"GPU samples are shared-device approximations and are not model-owned measurements",
		"response bodies and reasoning text are never persisted",
		"per-sample input digests cover the first request message list only; they do not attest server-side request transformations or effective runtime configuration",
	}
	if config.workloadMode() == WorkloadRetrieval {
		limitations = append(limitations,
			"retrieval prompt token counts are approximate character-derived estimates; no tokenizer route is available")
	}
	if config.workloadMode() == WorkloadVision {
		limitations = append(limitations,
			"runtime vision capability is unknown and was not detected; the operator explicitly acknowledged this uncertainty",
			"image token counts and vision backend identity are not exposed by the supported diagnostics API")
	}
	if config.ToolChoice != "" {
		limitations = append(limitations,
			"tool_choice is recorded as a request setting; the supported diagnostics API does not verify server-side tool behavior")
	}
	return RunRecord{
		SchemaVersion:      SchemaVersion,
		RunID:              runID,
		WorkloadVersion:    WorkloadVersion,
		StartedAt:          time.Now().UTC(),
		Status:             RunCompleted,
		Requested:          config,
		RequestedWorkloads: requestedWorkloadSelection(config.workloadSpecs()),
		EffectiveWorkloads: []WorkloadSelection{},
		ModelBefore:        modelBefore,
		Workloads:          make([]WorkloadResult, 0, 1),
		Limitations:        limitations,
	}
}

func requestedWorkloadSelection(specs []WorkloadSpec) []WorkloadSelection {
	selection := make([]WorkloadSelection, 0, len(specs))
	for _, spec := range specs {
		selection = append(selection, WorkloadSelection{
			Name: spec.Name, Category: spec.Category, Version: spec.Version,
		})
	}
	return selection
}

func effectiveWorkloadSelection(workloads []WorkloadResult) []WorkloadSelection {
	selection := make([]WorkloadSelection, 0, len(workloads))
	for _, workload := range workloads {
		if workload.Skipped != nil {
			continue
		}
		selection = append(selection, WorkloadSelection{
			Name: workload.Name, Category: workload.Category, Version: workload.Version,
		})
	}
	return selection
}

// determineRunStatus maps run context and workload outcomes to the final run
// status. Cancellation takes precedence; otherwise a partial workload count or
// budget exhaustion yields a partial run. A completed run that recorded
// operator-declared workload skips stays completed: explicit skips are not
// evidence of failure or partial coverage.
func determineRunStatus(runCtx context.Context, partial bool, workloadCount int, config RequestedConfiguration) RunStatus {
	if runCtx.Err() != nil {
		return RunCanceled
	}
	if partial || workloadCount != len(config.workloadSpecs()) {
		return RunPartial
	}
	return RunCompleted
}

// indexWorkloadSkips maps operator-declared skips by workload name. It is only
// consulted in standard mode; other modes ignore the declarations because their
// workload sets are fixed and known.
func indexWorkloadSkips(skips []WorkloadSkip) map[string]WorkloadSkip {
	if len(skips) == 0 {
		return nil
	}
	index := make(map[string]WorkloadSkip, len(skips))
	for _, skip := range skips {
		index[skip.Workload] = skip
	}
	return index
}

// skipWorkloadResult builds the fixed-identity result for a skipped workload.
// Identity fields stay pinned to the mode's expected spec and the reason is
// recorded verbatim; the workload contributes zero samples. Zero samples
// serialize as an empty JSON array so third-party consumers never see null.
func skipWorkloadResult(workload syntheticWorkload, skip WorkloadSkip) WorkloadResult {
	return WorkloadResult{
		Name:            workload.Name,
		Category:        workload.Category,
		Version:         workload.Version,
		ReasoningEffort: workload.ReasoningEffort,
		Skipped: &WorkloadSkipRecord{
			Reason:   skip.Reason,
			Evidence: skip.Evidence,
		},
		Samples: []SampleResult{},
	}
}

// observePostflightModel observes the model after the run completes. On failure
// it records the unavailability as a limitation rather than failing the run.
func observePostflightModel(runCtx context.Context, client *APIClient, backend, model string, record *RunRecord) {
	modelAfter, observationErr := client.ObserveReadyModel(runCtx, backend, model)
	if observationErr == nil {
		record.ModelAfter = modelAfter
	} else {
		record.Limitations = append(record.Limitations, "post_run_model_observation_unavailable")
	}
}

// runWorkloads executes the mode's workload set. Standard mode runs the
// synthetic suite; retrieval and generation modes each run their respective
// single workload. It preserves workload/iteration order and stops at the first
// budget exhaustion or context cancellation.
func runWorkloads(runCtx context.Context, client *APIClient, config RequestedConfiguration, record *RunRecord, skips map[string]WorkloadSkip, visionFixture VisionFixture) ([]WorkloadResult, bool) {
	switch config.workloadMode() {
	case WorkloadRetrieval:
		return runRetrievalWorkloads(runCtx, client, config, record)
	case WorkloadGeneration, WorkloadStress, WorkloadCacheSequence:
		return runGenerationWorkloads(runCtx, client, config, record)
	case WorkloadVision:
		return runVisionWorkloads(runCtx, client, config, record, visionFixture)
	}
	return runStandardWorkloads(runCtx, client, config, record, skips)
}

func runStandardWorkloads(runCtx context.Context, client *APIClient, config RequestedConfiguration,
	record *RunRecord, skips map[string]WorkloadSkip) ([]WorkloadResult, bool) {
	partial := false
	workloads := make([]WorkloadResult, 0, len(syntheticWorkloads))
	for _, workload := range syntheticWorkloads {
		if skip, declared := skips[workload.Name]; declared {
			// Record the operator-declared skip verbatim in the spec's fixed
			// positional slot with zero samples. A skipped workload never
			// issues a request, so it does not mark the run partial.
			workloads = append(workloads, skipWorkloadResult(workload, skip))
			continue
		}
		if runCtx.Err() != nil {
			break
		}
		workloadResult, budgetExhausted := runSingleWorkload(runCtx, client, workload, config, record)
		workloads = append(workloads, workloadResult)
		for _, sample := range workloadResult.Samples {
			if sample.Status != SampleCompleted {
				partial = true
			}
		}
		if budgetExhausted {
			partial = true
			break
		}
	}
	return workloads, partial
}

// runRetrievalWorkloads executes the single retrieval workload once per
// configured repetition. Each repetition derives a distinct deterministic
// archive and needle from the iteration index; no generated prompt, archive,
// needle, or answer is persisted.
func runRetrievalWorkloads(runCtx context.Context, client *APIClient, config RequestedConfiguration, record *RunRecord) ([]WorkloadResult, bool) {
	workloadResult := WorkloadResult{
		Name:     retrievalWorkloadName,
		Category: retrievalWorkloadCategory,
		Version:  RetrievalWorkloadVersion,
		Samples:  make([]SampleResult, 0, MaxRepetitions),
	}
	partial := false
	for iteration := 1; iteration <= config.Repetitions; iteration++ {
		if runCtx.Err() != nil {
			break
		}
		sample := runRetrievalSample(runCtx, client, config, iteration, record)
		workloadResult.Samples = append(workloadResult.Samples, sample)
		if sample.Status != SampleCompleted {
			partial = true
		}
		if sample.ErrorClass == "request_budget_exhausted" {
			partial = true
			break
		}
	}
	return []WorkloadResult{workloadResult}, partial
}

// runRetrievalSample executes one retrieval repetition: it generates the
// deterministic prompt in memory, sends a single request, and compares the
// response against the in-memory needle. The generated prompt and needle are
// never written to the record.
func runRetrievalSample(runCtx context.Context, client *APIClient, config RequestedConfiguration, iteration int, record *RunRecord) SampleResult {
	started := time.Now()
	sample := SampleResult{
		Iteration:                iteration,
		Status:                   SampleCompleted,
		Correctness:              CorrectnessNotEvaluated,
		Requests:                 make([]RequestMeasurement, 0, 1),
		ValidationChecksExpected: 1,
	}
	prompt, needle := buildRetrievalPrompt(*config.Retrieval, iteration)
	runner := &sampleRequestRunner{
		client: client,
		workload: syntheticWorkload{
			ValidatorKinds: [2]ValidatorKind{ValidatorExactString}, ValidatorCount: 1,
		},
		config: config,
		record: record,
		sample: &sample,
	}
	messages := []chatMessage{{Role: "user", Content: prompt}}
	sample.InputDigest = workloadInputDigest(messages)
	result, failed, exhausted := sendRequest(runCtx, runner, messages, false)
	if failed || exhausted {
		setSampleFailure(&sample, runCtx)
		finalizeSample(&sample, started, runCtx, client, config)
		return sample
	}
	recordTextCorrectness(&sample, result.Content, needle, "")
	finalizeSample(&sample, started, runCtx, client, config)
	return sample
}

// runGenerationWorkloads runs the fixed technical generation task serially
// under the same repetition, output-token, total-token, and time budgets as
// other modes. Generated text is evaluated as not_evaluated and is not stored.
func runGenerationWorkloads(runCtx context.Context, client *APIClient, config RequestedConfiguration, record *RunRecord) ([]WorkloadResult, bool) {
	name, category, version := generationWorkloadName, generationWorkloadCategory, GenerationWorkloadVersion
	if config.workloadMode() == WorkloadStress {
		name, category, version = stressWorkloadName, stressWorkloadCategory, StressWorkloadVersion
	} else if config.workloadMode() == WorkloadCacheSequence {
		name, category, version = cacheSequenceWorkloadName, cacheSequenceCategory, CacheSequenceWorkloadVersion
	}
	workload := syntheticWorkload{
		Name:       name,
		Category:   category,
		Version:    version,
		UserPrompt: generationPrompt,
	}
	workloadResult := WorkloadResult{
		Name: workload.Name, Category: workload.Category, Version: workload.Version,
		Samples: make([]SampleResult, 0, config.Repetitions),
	}
	partial := false
	for iteration := 1; iteration <= config.Repetitions; iteration++ {
		if runCtx.Err() != nil {
			break
		}
		sample, exhausted := runGenerationSample(runCtx, client, workload, config, iteration, record)
		workloadResult.Samples = append(workloadResult.Samples, sample)
		if sample.Status != SampleCompleted {
			partial = true
		}
		if exhausted {
			partial = true
			break
		}
	}
	return []WorkloadResult{workloadResult}, partial
}

// runGenerationSample sends one fixed generation prompt. Correctness remains
// not_evaluated because the generated prose is not compared or persisted.
func runGenerationSample(runCtx context.Context, client *APIClient, workload syntheticWorkload, config RequestedConfiguration, iteration int, record *RunRecord) (SampleResult, bool) {
	started := time.Now()
	sample := SampleResult{
		Iteration: iteration, Status: SampleCompleted,
		Correctness: CorrectnessNotEvaluated,
		Requests:    make([]RequestMeasurement, 0, 1),
	}
	runner := &sampleRequestRunner{
		client: client, workload: workload, config: config,
		record: record, sample: &sample,
	}
	messages := []chatMessage{{Role: "user", Content: workload.UserPrompt}}
	sample.InputDigest = workloadInputDigest(messages)
	_, failed, exhausted := sendRequest(runCtx, runner, messages, false)
	if failed || exhausted {
		setSampleFailure(&sample, runCtx)
		finalizeSample(&sample, started, runCtx, client, config)
		return sample, exhausted
	}
	finalizeSample(&sample, started, runCtx, client, config)
	return sample, false
}

// buildVisionFixture is the seam over which the deterministic vision fixture
// is generated. Tests override it to exercise the generation-failure path.
var buildVisionFixture = BuildVisionFixture

// prepareVisionFixture generates the deterministic vision fixture and wraps any
// generation failure in an actionable error that identifies the failing stage:
// fixture generation happens before any model or network preflight, so the
// operator can attribute the failure to the deterministic local build, not to
// the backend or inference stack.
func prepareVisionFixture() (VisionFixture, error) {
	if descriptor, ok := WorkloadDescriptorFor(VisionWorkloadName); !ok ||
		descriptor.Mode != WorkloadVision || descriptor.ValidatorCount < 1 {
		return VisionFixture{}, errors.New("vision workload descriptor is missing or invalid")
	}
	fixture, err := buildVisionFixture()
	if err != nil {
		return VisionFixture{}, fmt.Errorf("vision fixture generation failed before any model request: %w", err)
	}
	return fixture, nil
}

// runVisionWorkloads executes the deterministic vision workload with the
// fixture built during the run preflight. Generation never fails silently
// here: the fixture is already validated and the failure path was returned
// as a wrapped actionable error in Run.
func runVisionWorkloads(runCtx context.Context, client *APIClient, config RequestedConfiguration, record *RunRecord, fixture VisionFixture) ([]WorkloadResult, bool) {
	descriptor, _ := WorkloadDescriptorFor(VisionWorkloadName) // validated before preflight by prepareVisionFixture
	workload := syntheticWorkload{
		Name: descriptor.Name, Category: descriptor.Category, Version: descriptor.Version,
		UserPrompt:     "Read the image. Return exactly the four quadrant colors in this order: top-left, top-right, bottom-left, bottom-right. Use lowercase color names separated by comma and space.",
		Expected:       fixture.Expected,
		ValidatorKinds: descriptor.ValidatorKinds, ValidatorCount: descriptor.ValidatorCount,
	}
	result := WorkloadResult{
		Name: workload.Name, Category: workload.Category, Version: workload.Version,
		InputMedia: &InputMediaMeasurement{
			Encoding: "png", Width: fixture.Width, Height: fixture.Height, EncodedBytes: len(fixture.PNG),
		},
		Samples: make([]SampleResult, 0, config.Repetitions),
	}
	partial := false
	for iteration := 1; iteration <= config.Repetitions; iteration++ {
		if runCtx.Err() != nil {
			break
		}
		sample, exhausted := runVisionSample(runCtx, client, workload, fixture, config, iteration, record)
		result.Samples = append(result.Samples, sample)
		if sample.Status != SampleCompleted {
			partial = true
		}
		if exhausted {
			partial = true
			break
		}
	}
	return []WorkloadResult{result}, partial
}

func runVisionSample(runCtx context.Context, client *APIClient, workload syntheticWorkload, fixture VisionFixture, config RequestedConfiguration, iteration int, record *RunRecord) (SampleResult, bool) {
	started := time.Now()
	sample := SampleResult{
		Iteration: iteration, Status: SampleCompleted, Correctness: CorrectnessNotEvaluated,
		Requests: make([]RequestMeasurement, 0, 1), ValidationChecksExpected: workload.ValidatorCount,
	}
	messages := []chatMessage{{
		Role: "user", Content: workload.UserPrompt,
		Images: []imagePart{{MIMEType: fixture.MIMEType, Data: fixture.PNG}},
	}}
	sample.InputDigest = workloadInputDigest(messages)
	runner := &sampleRequestRunner{
		client: client, workload: workload, config: config, record: record, sample: &sample,
	}
	result, failed, exhausted := sendRequest(runCtx, runner, messages, false)
	if failed || exhausted {
		setSampleFailure(&sample, runCtx)
		finalizeSample(&sample, started, runCtx, client, config)
		return sample, exhausted
	}
	recordValidationOutcome(&sample, EvaluateWorkloadValidator(
		ValidatorSpec{Kind: ValidatorExactString, Exact: fixture.Expected}, result.Content, result.ToolCalls,
	))
	finalizeSample(&sample, started, runCtx, client, config)
	return sample, false
}

// runSingleWorkload executes all repetitions for one workload. It stops at the
// first context cancellation or budget exhaustion. The returned workload result
// contains the samples gathered so far; budgetExhausted is true when the sample
// budget ran out before all repetitions completed.
func runSingleWorkload(runCtx context.Context, client *APIClient, workload syntheticWorkload, config RequestedConfiguration, record *RunRecord) (WorkloadResult, bool) {
	workloadResult := WorkloadResult{
		Name:            workload.Name,
		Category:        workload.Category,
		Version:         workload.Version,
		ReasoningEffort: workload.ReasoningEffort,
		Samples:         make([]SampleResult, 0, MaxRepetitions),
	}
	for iteration := 1; iteration <= config.Repetitions; iteration++ {
		if runCtx.Err() != nil {
			break
		}
		sample, exhausted := runSample(runCtx, client, workload, config, iteration, record)
		workloadResult.Samples = append(workloadResult.Samples, sample)
		if exhausted {
			return workloadResult, true
		}
	}
	return workloadResult, false
}

// sampleRequestRunner holds the request-scoped state shared by sendRequest and
// runSample: the client, workload, configuration, run record, and sample result.
type sampleRequestRunner struct {
	client   *APIClient
	workload syntheticWorkload
	config   RequestedConfiguration
	record   *RunRecord
	sample   *SampleResult
}

func sendRequest(ctx context.Context, runner *sampleRequestRunner, messages []chatMessage, allowTools bool) (chatResult, bool, bool) {
	remaining := runner.config.TokenBudget - runner.record.OutputTokensReserved
	if remaining < 1 {
		runner.sample.ErrorClass = "request_budget_exhausted"
		return chatResult{}, true, true
	}
	maxTokens := runner.config.MaxOutput
	if maxTokens > remaining {
		maxTokens = remaining
	}
	runner.record.OutputTokensReserved += maxTokens
	result, errorClass := runner.client.Complete(ctx, runner.config.Model, messages, runner.workload, runner.config, maxTokens, allowTools)
	runner.sample.Requests = append(runner.sample.Requests, result.Measure)
	if len(runner.sample.Requests) <= runner.workload.ValidatorCount {
		runner.sample.ValidationChecksAttempted++
	}
	runner.sample.InputBytes += result.Measure.PromptBytes
	runner.sample.OutputBytes += result.Measure.OutputBytes
	if errorClass != "" {
		runner.sample.ErrorClass = errorClass
		return result, true, false
	}
	return result, false, false
}

func setSampleFailure(sample *SampleResult, ctx context.Context) {
	if ctx.Err() != nil {
		sample.Status = SampleCanceled
		sample.ErrorClass = "request_canceled"
		return
	}
	sample.Status = SampleFailed
	if sample.ErrorClass == "" {
		sample.ErrorClass = "request_failed"
	}
}

func newRunID() (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return "bench-" + hex.EncodeToString(random[:]), nil
}

func floatPointer(value float64) *float64 {
	return &value
}
