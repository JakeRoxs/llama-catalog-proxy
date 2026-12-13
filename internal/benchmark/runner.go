package benchmark

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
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
}

func Run(ctx context.Context, options RunOptions) (RunRecord, error) {
	config, err := requestedConfiguration(options)
	if err != nil {
		return RunRecord{}, err
	}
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
	workloads, partial := runWorkloads(runCtx, options.Client, config, &record)
	record.Workloads = workloads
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
	if !options.AllowInterference {
		return RequestedConfiguration{}, errors.New("live benchmark requires --allow-active-inference-interference")
	}
	if options.Client == nil {
		return RequestedConfiguration{}, errors.New("benchmark diagnostics client is required")
	}
	if options.TimeBudget == 0 {
		options.TimeBudget = MaxRunDuration
	}
	if options.TokenBudget == 0 {
		options.TokenBudget = MaxTotalTokenBudget
	}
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
	mode, err := normalizeWorkloadMode(options.WorkloadMode)
	if err != nil {
		return RequestedConfiguration{}, err
	}
	config.WorkloadMode = mode
	config.StressAcknowledged = options.AllowStressWorkload
	if mode == WorkloadRetrieval {
		if options.Retrieval == nil {
			return RequestedConfiguration{}, errRetrievalSettingsRequired
		}
		settings := *options.Retrieval
		if err := settings.validate(); err != nil {
			return RequestedConfiguration{}, err
		}
		config.Retrieval = &settings
	} else if options.Retrieval != nil {
		return RequestedConfiguration{}, errors.New("retrieval settings are only valid in retrieval mode")
	}
	if mode == WorkloadStress {
		if !options.AllowStressWorkload {
			return RequestedConfiguration{}, errors.New("stress workload requires explicit stress-load acknowledgement")
		}
		if options.Repetitions != StressRepetitions {
			return RequestedConfiguration{}, fmt.Errorf("stress workload uses exactly %d repetitions", StressRepetitions)
		}
	} else if options.AllowStressWorkload {
		return RequestedConfiguration{}, errors.New("stress-load acknowledgement is only valid in stress mode")
	}
	if mode == WorkloadCacheSequence && options.Repetitions != CacheSequenceRepetitions {
		return RequestedConfiguration{}, fmt.Errorf("cache sequence uses exactly %d repetitions", CacheSequenceRepetitions)
	}
	if err := validateRequestedConfiguration(config); err != nil {
		return RequestedConfiguration{}, err
	}
	return config, nil
}

func validateRequestedConfiguration(config RequestedConfiguration) error {
	return config.Validate()
}

func runSample(ctx context.Context, client *APIClient, workload syntheticWorkload, config RequestedConfiguration, iteration int, record *RunRecord) (SampleResult, bool) {
	started := time.Now()
	sample, messages := newSampleAndMessages(workload, iteration)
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
		recordTextCorrectness(&sample, first.Content, workload.Expected, "")
	}
	finalizeSample(&sample, started, ctx, client, config)
	return sample, exhausted
}

// newSampleAndMessages constructs a fresh SampleResult and the initial chat
// message sequence for a workload. It preserves the system prompt when present.
func newSampleAndMessages(workload syntheticWorkload, iteration int) (SampleResult, []chatMessage) {
	sample := SampleResult{
		Iteration:   iteration,
		Status:      SampleCompleted,
		Correctness: CorrectnessNotEvaluated,
		Requests:    make([]RequestMeasurement, 0, 2),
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
	toolOutput, ok := toolRoundTripOutput(first.ToolCalls, "TOOL_ROUND_TRIP_OK")
	if !ok {
		sample.Correctness = CorrectnessFailed
		sample.ErrorClass = "invalid_tool_call"
		return false
	}
	messages = append(messages, chatMessage{Role: "assistant", ToolCalls: first.ToolCalls})
	messages = append(messages, chatMessage{Role: "tool", ToolCallID: first.ToolCalls[0].ID, Content: toolOutput})
	second, secondFailed, secondExhausted := sendRequest(ctx, runner, messages, false)
	if secondFailed || secondExhausted {
		setSampleFailure(sample, ctx)
		return secondExhausted
	}
	recordTextCorrectness(sample, second.Content, workload.Expected, "unexpected_tool_output")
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
	if strings.TrimSpace(content) == expected {
		sample.Correctness = CorrectnessPassed
		return
	}
	sample.Correctness = CorrectnessFailed
	if mismatchErrorClass != "" {
		sample.ErrorClass = mismatchErrorClass
	}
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
	}
	if config.workloadMode() == WorkloadRetrieval {
		limitations = append(limitations,
			"retrieval prompt token counts are approximate character-derived estimates; no tokenizer route is available")
	}
	return RunRecord{
		SchemaVersion:   SchemaVersion,
		RunID:           runID,
		WorkloadVersion: WorkloadVersion,
		StartedAt:       time.Now().UTC(),
		Status:          RunCompleted,
		Requested:       config,
		ModelBefore:     modelBefore,
		Workloads:       make([]WorkloadResult, 0, 1),
		Limitations:     limitations,
	}
}

// determineRunStatus maps run context and workload outcomes to the final run
// status. Cancellation takes precedence; otherwise a partial workload count or
// budget exhaustion yields a partial run.
func determineRunStatus(runCtx context.Context, partial bool, workloadCount int, config RequestedConfiguration) RunStatus {
	if runCtx.Err() != nil {
		return RunCanceled
	}
	if partial || workloadCount != len(config.workloadSpecs()) {
		return RunPartial
	}
	return RunCompleted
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
func runWorkloads(runCtx context.Context, client *APIClient, config RequestedConfiguration, record *RunRecord) ([]WorkloadResult, bool) {
	if config.workloadMode() == WorkloadRetrieval {
		return runRetrievalWorkloads(runCtx, client, config, record)
	}
	if config.workloadMode() == WorkloadGeneration || config.workloadMode() == WorkloadStress ||
		config.workloadMode() == WorkloadCacheSequence {
		return runGenerationWorkloads(runCtx, client, config, record)
	}
	partial := false
	workloads := make([]WorkloadResult, 0, len(syntheticWorkloads))
	for _, workload := range syntheticWorkloads {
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
		Iteration:   iteration,
		Status:      SampleCompleted,
		Correctness: CorrectnessNotEvaluated,
		Requests:    make([]RequestMeasurement, 0, 1),
	}
	prompt, needle := buildRetrievalPrompt(*config.Retrieval, iteration)
	runner := &sampleRequestRunner{
		client: client,
		config: config,
		record: record,
		sample: &sample,
	}
	messages := []chatMessage{{Role: "user", Content: prompt}}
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
	_, failed, exhausted := sendRequest(runCtx, runner, messages, false)
	if failed || exhausted {
		setSampleFailure(&sample, runCtx)
		finalizeSample(&sample, started, runCtx, client, config)
		return sample, exhausted
	}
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
