package benchmark

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/correlation"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modeldiagnostics"
)

const (
	SchemaVersion       = 1
	WorkloadVersion     = "1"
	MaxRepetitions      = 3
	MaxOutputTokens     = 128
	MaxRunDuration      = 5 * time.Minute
	MaxReportBytes      = 2 << 20
	MaxRequests         = 21
	MaxTotalTokenBudget = 4096
	DefaultOutputDir    = "benchmark-runs"
	RequiredConcurrency = 1
)

var (
	runIDPattern     = regexp.MustCompile(`^bench-[0-9a-f]{32}$`)
	requestIDPattern = regexp.MustCompile(`^(?:[0-9a-f]{32}|req-[0-9]{1,64})$`)
)

type CacheState string
type ToolChoiceMode string

const (
	CacheUnknown CacheState = "unknown"
	CacheWarm    CacheState = "warm"
	CacheCold    CacheState = "cold"

	ToolChoiceAuto     ToolChoiceMode = "auto"
	ToolChoiceRequired ToolChoiceMode = "required"
	ToolChoiceNone     ToolChoiceMode = "none"
)

type RunStatus string

const (
	RunCompleted RunStatus = "completed"
	RunCanceled  RunStatus = "canceled"
	RunPartial   RunStatus = "partial"
)

type SampleStatus string

const (
	SampleCompleted SampleStatus = "completed"
	SampleFailed    SampleStatus = "failed"
	SampleCanceled  SampleStatus = "canceled"
)

// SkipReason is the bounded, closed set of explicit reasons a workload result
// can carry when it was deliberately not executed. Validation rejects unknown
// or empty values; the set is never extended by inference from missing
// capability evidence.
type SkipReason string

const (
	// MaxWorkloadSkipEvidenceBytes bounds operator-supplied evidence persisted
	// with an explicit workload skip.
	MaxWorkloadSkipEvidenceBytes = 256

	// SkipReasonUnsupportedWorkload records a workload declared inapplicable
	// by positive configured or runtime evidence.
	SkipReasonUnsupportedWorkload SkipReason = "unsupported_workload"
	// SkipReasonOperatorExcluded records a workload the operator explicitly
	// excluded from the run.
	SkipReasonOperatorExcluded SkipReason = "operator_excluded"
)

// WorkloadSkipRecord is the explicit, bounded record of a workload that was
// deliberately not executed. A skipped workload is distinct from transport and
// model failure: it carries zero samples, never counts toward attempted
// requests, and keeps its fixed identity fields from the mode's expected spec.
// Reports without this field are legacy runs and decode as not skipped.
type WorkloadSkipRecord struct {
	Reason   SkipReason `json:"reason"`
	Evidence string     `json:"evidence,omitempty"`
}

type CorrectnessStatus string

const (
	CorrectnessPassed       CorrectnessStatus = "passed"
	CorrectnessFailed       CorrectnessStatus = "failed"
	CorrectnessNotEvaluated CorrectnessStatus = "not_evaluated"
)

type RequestedConfiguration struct {
	Backend                   string            `json:"backend"`
	Model                     string            `json:"model"`
	Temperature               float64           `json:"temperature"`
	TopP                      float64           `json:"top_p"`
	MaxOutput                 int               `json:"max_output_tokens"`
	Reasoning                 string            `json:"reasoning_effort,omitempty"`
	CacheState                CacheState        `json:"declared_cache_state"`
	CacheEvidence             string            `json:"cache_state_verification"`
	Repetitions               int               `json:"repetitions"`
	Concurrency               int               `json:"concurrency"`
	TimeBudget                string            `json:"time_budget"`
	TokenBudget               int               `json:"max_output_token_budget"`
	Streaming                 bool              `json:"streaming,omitempty"`
	WorkloadMode              WorkloadMode      `json:"workload_mode"`
	Retrieval                 *RetrievalOptions `json:"retrieval,omitempty"`
	StressAcknowledged        bool              `json:"stress_load_acknowledged,omitempty"`
	VisionUnknownAcknowledged bool              `json:"vision_capability_unknown_acknowledged,omitempty"`
	ToolChoice                ToolChoiceMode    `json:"tool_choice,omitempty"`
}

type ModelObservation struct {
	State       string                                   `json:"state"`
	ObservedAt  time.Time                                `json:"observed_at,omitempty"`
	Coverage    string                                   `json:"coverage,omitempty"`
	Identity    modeldiagnostics.ModelIdentity           `json:"identity"`
	Lifecycle   *modeldiagnostics.ModelLifecycleSnapshot `json:"lifecycle,omitempty"`
	Provenance  *modeldiagnostics.Provenance             `json:"provenance,omitempty"`
	Activity    *modeldiagnostics.ActivityMeasurement    `json:"activity,omitempty"`
	GPUWindow   *modeldiagnostics.SharedGPUWindow        `json:"approximate_shared_gpu_window,omitempty"`
	ConfigState string                                   `json:"applied_inference_configuration_state"`
}

type RequestMeasurement struct {
	RequestID              string                        `json:"request_id,omitempty"`
	StartedAt              time.Time                     `json:"started_at"`
	EndedAt                time.Time                     `json:"ended_at"`
	ResponseStartMS        *float64                      `json:"response_start_ms,omitempty"`
	FirstOutputMS          *float64                      `json:"first_output_ms,omitempty"`
	FirstReasoningMS       *float64                      `json:"first_reasoning_ms,omitempty"`
	FirstAnswerMS          *float64                      `json:"first_answer_ms,omitempty"`
	StreamEndMS            *float64                      `json:"stream_end_ms,omitempty"`
	HTTPStatus             int                           `json:"http_status,omitempty"`
	RequestBytes           int                           `json:"request_bytes"`
	PromptBytes            int                           `json:"prompt_bytes"`
	ResponseBytes          int                           `json:"response_bytes,omitempty"`
	OutputBytes            int                           `json:"output_bytes,omitempty"`
	MaxTokens              int                           `json:"max_output_tokens"`
	ToolChoice             ToolChoiceMode                `json:"tool_choice,omitempty"`
	ProxyObservation       *correlation.ProxyObservation `json:"proxy_observation,omitempty"`
	DiagnosticState        string                        `json:"diagnostic_state"`
	FinishReason           string                        `json:"finish_reason,omitempty"`
	DraftTokens            *int                          `json:"draft_tokens,omitempty"`
	DraftAccepted          *int                          `json:"draft_tokens_accepted,omitempty"`
	StreamPromptTokens     *int                          `json:"stream_prompt_tokens,omitempty"`
	StreamCompletionTokens *int                          `json:"stream_completion_tokens,omitempty"`
	ErrorClass             string                        `json:"error_class,omitempty"`
}

type WorkloadResult struct {
	Name            string                 `json:"name"`
	Category        string                 `json:"category"`
	Version         string                 `json:"version"`
	ReasoningEffort string                 `json:"reasoning_effort,omitempty"`
	InputMedia      *InputMediaMeasurement `json:"input_media,omitempty"`
	Skipped         *WorkloadSkipRecord    `json:"skipped,omitempty"`
	Samples         []SampleResult         `json:"samples"`
}

type InputMediaMeasurement struct {
	Encoding     string `json:"encoding"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	EncodedBytes int    `json:"encoded_bytes"`
}

// WorkloadSelection is the bounded identity of a workload selected for a run.
// It deliberately excludes prompts, answers, and runtime capability claims.
type WorkloadSelection struct {
	Name     string `json:"name"`
	Category string `json:"category"`
	Version  string `json:"version"`
}

type SampleResult struct {
	Iteration    int               `json:"iteration"`
	Status       SampleStatus      `json:"status"`
	Correctness  CorrectnessStatus `json:"correctness"`
	DurationMS   *float64          `json:"duration_ms,omitempty"`
	RequestCount int               `json:"request_count"`
	InputBytes   int               `json:"input_bytes"`
	OutputBytes  int               `json:"output_bytes"`
	// InputDigest fingerprints the generated workload input of this sample:
	// SHA-256 hex over the canonical encoding of the first request's message
	// list. It is a deterministic content fingerprint for reproduction only;
	// it is not cryptographic attestation and does not prove the applied
	// inference configuration. Empty values remain valid so reports written
	// before this field existed decode unchanged.
	InputDigest               string               `json:"input_digest,omitempty"`
	Requests                  []RequestMeasurement `json:"requests"`
	ValidationChecksExpected  int                  `json:"validation_checks_expected,omitempty"`
	ValidationChecksAttempted int                  `json:"validation_checks_attempted,omitempty"`
	ValidationChecks          []ValidationOutcome  `json:"validation_checks,omitempty"`
	ErrorClass                string               `json:"error_class,omitempty"`
}

type RunRecord struct {
	SchemaVersion   int                    `json:"schema_version"`
	RunID           string                 `json:"run_id"`
	WorkloadVersion string                 `json:"workload_version"`
	StartedAt       time.Time              `json:"started_at"`
	CompletedAt     time.Time              `json:"completed_at,omitzero"`
	Status          RunStatus              `json:"status"`
	Requested       RequestedConfiguration `json:"requested"`
	// RequestedWorkloads and EffectiveWorkloads are present in new reports.
	// Nil values are accepted only for legacy reports written before these
	// fields existed; an empty-but-nonnil effective list is a valid all-skipped
	// selection.
	RequestedWorkloads   []WorkloadSelection `json:"requested_workloads"`
	EffectiveWorkloads   []WorkloadSelection `json:"effective_workloads"`
	OutputTokensReserved int                 `json:"output_tokens_reserved"`
	Validation           *ValidationSummary  `json:"validation,omitempty"`
	ModelBefore          *ModelObservation   `json:"model_before,omitempty"`
	ModelAfter           *ModelObservation   `json:"model_after,omitempty"`
	Workloads            []WorkloadResult    `json:"workloads"`
	Limitations          []string            `json:"limitations"`
}

func (r RunRecord) Validate() error {
	if err := r.validateRunMetadata(); err != nil {
		return err
	}
	if err := r.Requested.Validate(); err != nil {
		return err
	}
	if err := r.validateOutputTokens(); err != nil {
		return err
	}
	if err := r.validateCompletedAt(); err != nil {
		return err
	}
	if err := r.validateRunStatus(); err != nil {
		return err
	}
	if err := r.validateModelObservations(); err != nil {
		return err
	}
	if err := r.validateLimitations(); err != nil {
		return err
	}
	if err := r.validateWorkloadCount(); err != nil {
		return err
	}
	if err := r.validateWorkloadSelection(); err != nil {
		return err
	}
	if err := r.validateRequestAndTokenBudgets(); err != nil {
		return err
	}
	if err := r.validateToolChoiceConsistency(); err != nil {
		return err
	}
	return r.validateValidationSummary()
}

// validateToolChoiceConsistency enforces report integrity between the
// run-level tool-choice declaration and the per-request tool-choice evidence.
// Empty request-level values are accepted everywhere; legacy reports with
// both values absent remain valid. A non-empty request-level value must
// match the declaration, and tool-choice evidence is only admissible on the
// tool-round-trip workload.
func (r RunRecord) validateToolChoiceConsistency() error {
	for _, workload := range r.Workloads {
		if err := validateWorkloadToolChoices(workload, r.Requested.ToolChoice); err != nil {
			return err
		}
	}
	return nil
}

func validateWorkloadToolChoices(workload WorkloadResult, declared ToolChoiceMode) error {
	toolWorkload := workloadIsToolWorkload(workload.Name)
	for _, sample := range workload.Samples {
		for _, request := range sample.Requests {
			if request.ToolChoice == "" {
				continue
			}
			if !toolWorkload {
				return errors.New("benchmark run contains tool-choice evidence on a non-tool workload")
			}
			if request.ToolChoice != declared {
				return errors.New("benchmark run contains a request tool choice inconsistent with the declared configuration")
			}
		}
	}
	return nil
}

// workloadIsToolWorkload reports whether a workload name denotes the standard
// registry workload that exercises tool round-trips.
func workloadIsToolWorkload(name string) bool {
	descriptor, ok := WorkloadDescriptorFor(name)
	return ok && descriptor.WorkloadRequirements.ToolRoundTrip
}

// validateWorkloadSelection validates the explicit request/effective split.
// Older reports omit both lists and remain valid; new reports must provide
// both lists and accurately reflect their workload outcomes.
func (r RunRecord) validateWorkloadSelection() error {
	if r.RequestedWorkloads == nil && r.EffectiveWorkloads == nil {
		return nil
	}
	if r.RequestedWorkloads == nil || r.EffectiveWorkloads == nil {
		return errors.New("benchmark run contains an incomplete workload selection")
	}
	specs := r.Requested.workloadSpecs()
	if len(r.RequestedWorkloads) != len(specs) {
		return errors.New("benchmark run contains an invalid requested workload selection")
	}
	for i, spec := range specs {
		if !selectionMatchesSpec(r.RequestedWorkloads[i], spec) {
			return errors.New("benchmark run contains an invalid requested workload selection")
		}
	}
	expectedEffective := make([]WorkloadSelection, 0, len(r.Workloads))
	for _, workload := range r.Workloads {
		if workload.Skipped != nil {
			continue
		}
		expectedEffective = append(expectedEffective, WorkloadSelection{
			Name: workload.Name, Category: workload.Category, Version: workload.Version,
		})
	}
	if len(r.EffectiveWorkloads) != len(expectedEffective) {
		return errors.New("benchmark run contains an invalid effective workload selection")
	}
	for i, expected := range expectedEffective {
		if r.EffectiveWorkloads[i] != expected {
			return errors.New("benchmark run contains an invalid effective workload selection")
		}
	}
	return nil
}

func selectionMatchesSpec(selection WorkloadSelection, spec WorkloadSpec) bool {
	return selection.Name == spec.Name && selection.Category == spec.Category &&
		selection.Version == spec.Version
}

// validateRunMetadata checks the run identity, version, and start timestamp.
func (r RunRecord) validateRunMetadata() error {
	if r.SchemaVersion != SchemaVersion || !runIDPattern.MatchString(r.RunID) ||
		r.WorkloadVersion != WorkloadVersion || r.StartedAt.IsZero() {
		return errors.New("invalid benchmark run metadata")
	}
	return nil
}

// validateOutputTokens checks the reserved output token budget.
func (r RunRecord) validateOutputTokens() error {
	if r.OutputTokensReserved < 0 || r.OutputTokensReserved > r.Requested.TokenBudget {
		return errors.New("benchmark output token budget exceeded")
	}
	return nil
}

// validateCompletedAt checks the completion timestamp semantics.
func (r RunRecord) validateCompletedAt() error {
	if r.CompletedAt.IsZero() && r.Status != RunCanceled {
		return errors.New("incomplete benchmark run must be marked canceled")
	}
	if !r.CompletedAt.IsZero() && r.CompletedAt.Before(r.StartedAt) {
		return errors.New("benchmark run completion precedes start")
	}
	return nil
}

// validateRunStatus checks the run status enumeration.
func (r RunRecord) validateRunStatus() error {
	if r.Status != RunCompleted && r.Status != RunCanceled && r.Status != RunPartial {
		return errors.New("invalid benchmark run status")
	}
	return nil
}

// validateModelObservations checks the pre- and post-run model observations.
func (r RunRecord) validateModelObservations() error {
	if !validModelObservation(r.ModelBefore, r.Requested.Backend, r.Requested.Model) {
		return errors.New("benchmark run contains an invalid pre-run model observation")
	}
	if r.ModelAfter != nil && !validModelObservation(r.ModelAfter, r.Requested.Backend, r.Requested.Model) {
		return errors.New("benchmark run contains an invalid post-run model observation")
	}
	return nil
}

// validateLimitations checks the limitations list count and each entry.
func (r RunRecord) validateLimitations() error {
	if len(r.Limitations) > 16 {
		return errors.New("benchmark run contains too many limitations")
	}
	for _, limitation := range r.Limitations {
		if limitation == "" || len(limitation) > 256 || !utf8.ValidString(limitation) {
			return errors.New("benchmark run contains an invalid limitation")
		}
	}
	return nil
}

// validateWorkloadCount checks the workload count against the mode's specs.
func (r RunRecord) validateWorkloadCount() error {
	specs := r.Requested.workloadSpecs()
	if specs == nil || len(r.Workloads) > len(specs) ||
		(r.Status == RunCompleted && len(r.Workloads) != len(specs)) {
		return errors.New("benchmark run has an unexpected workload count")
	}
	return nil
}

// validateRequestAndTokenBudgets accumulates per-workload request and reserved
// token counts and checks them against the configured limits.
func (r RunRecord) validateRequestAndTokenBudgets() error {
	requests := 0
	reservedTokens := 0
	for i := range r.Workloads {
		if err := r.validateWorkload(i, &requests, &reservedTokens); err != nil {
			return err
		}
	}
	if requests > MaxRequests || reservedTokens != r.OutputTokensReserved ||
		reservedTokens > r.Requested.TokenBudget {
		return errors.New("benchmark request or token budget exceeded")
	}
	return nil
}

func (r RunRecord) validateValidationSummary() error {
	if r.Validation == nil {
		return nil
	}
	summary := r.Validation
	if !validValidationSummaryCounts(summary) {
		return errors.New("benchmark run contains an invalid validation summary")
	}
	counts, err := validationOutcomeCounts(r.Workloads)
	if err != nil {
		return err
	}
	if counts.attempted != summary.AttemptedChecks || counts.completed != summary.CompletedChecks ||
		counts.passed != summary.PassedChecks || counts.failed != summary.FailedChecks {
		return errors.New("benchmark validation summary does not match sample outcomes")
	}
	return nil
}

func validValidationSummaryCounts(summary *ValidationSummary) bool {
	return !(summary.ExpectedChecks < 0 || summary.AttemptedChecks < 0 ||
		summary.CompletedChecks < 0 || summary.PassedChecks < 0 ||
		summary.FailedChecks < 0 || summary.NotEvaluatedChecks < 0 ||
		summary.AttemptedChecks > summary.ExpectedChecks ||
		summary.CompletedChecks > summary.AttemptedChecks ||
		summary.PassedChecks+summary.FailedChecks != summary.CompletedChecks ||
		summary.NotEvaluatedChecks != summary.ExpectedChecks-summary.CompletedChecks)
}

type validationCounts struct {
	attempted int
	completed int
	passed    int
	failed    int
}

func validationOutcomeCounts(workloads []WorkloadResult) (validationCounts, error) {
	var counts validationCounts
	for _, workload := range workloads {
		expectedPerSample := workloadValidatorCount(workload.Name)
		for _, sample := range workload.Samples {
			sampleCounts, err := sampleValidationOutcomeCounts(sample, expectedPerSample)
			if err != nil {
				return validationCounts{}, err
			}
			counts.add(sampleCounts)
		}
	}
	return counts, nil
}

func sampleValidationOutcomeCounts(sample SampleResult, expectedPerSample int) (validationCounts, error) {
	if sample.ValidationChecksExpected != expectedPerSample ||
		sample.ValidationChecksAttempted < 0 ||
		sample.ValidationChecksAttempted > sample.ValidationChecksExpected ||
		len(sample.ValidationChecks) > sample.ValidationChecksAttempted {
		return validationCounts{}, errors.New("benchmark run contains invalid sample validation checks")
	}
	counts := validationCounts{attempted: sample.ValidationChecksAttempted}
	for _, check := range sample.ValidationChecks {
		if !validValidatorKind(check.Kind) ||
			(check.Status != CorrectnessPassed && check.Status != CorrectnessFailed) ||
			!validValidationErrorClass(check.ErrorClass, check.Status) {
			return validationCounts{}, errors.New("benchmark run contains invalid validation outcome")
		}
		counts.completed++
		if check.Status == CorrectnessPassed {
			counts.passed++
		} else {
			counts.failed++
		}
	}
	return counts, nil
}

func (counts *validationCounts) add(other validationCounts) {
	counts.attempted += other.attempted
	counts.completed += other.completed
	counts.passed += other.passed
	counts.failed += other.failed
}

// validateWorkload validates a single workload's metadata and all of its samples.
// It accumulates request and reserved-token counts into the provided counters.
func (r RunRecord) validateWorkload(i int, requests *int, reservedTokens *int) error {
	specs := r.Requested.workloadSpecs()
	if i >= len(specs) {
		return errors.New("benchmark run contains an invalid workload")
	}
	expected := specs[i]
	workload := r.Workloads[i]
	if workload.Name != expected.Name || workload.Category != expected.Category ||
		workload.Version != expected.Version || workload.ReasoningEffort != expected.Reasoning ||
		len(workload.Samples) > r.Requested.Repetitions {
		return errors.New("benchmark run contains an invalid workload")
	}
	if workload.Skipped != nil {
		return r.validateSkippedWorkload(workload)
	}
	if expected.Name == VisionWorkloadName {
		if !validVisionMediaMeasurement(workload.InputMedia) {
			return errors.New("benchmark run contains invalid vision media measurements")
		}
	} else if workload.InputMedia != nil {
		return errors.New("benchmark run contains unexpected media measurements")
	}
	if err := r.validateWorkloadSamples(workload, requests, reservedTokens); err != nil {
		return err
	}
	if r.Status == RunCompleted && workload.Skipped == nil && len(workload.Samples) != r.Requested.Repetitions {
		return errors.New("completed benchmark run is missing samples")
	}
	return nil
}

func validVisionMediaMeasurement(media *InputMediaMeasurement) bool {
	return media != nil && media.Encoding == "png" &&
		media.Width == VisionImageWidth && media.Height == VisionImageHeight &&
		media.EncodedBytes > 0 && media.EncodedBytes <= MaxVisionImageBytes
}

// validateSkippedWorkload validates a skipped workload's zero-sample, fixed-identity
// representation. Any sample, unknown reason, missing reason, or unbounded evidence
// is an ambiguous or malformed representation and is rejected; a reason without
// evidence is ambiguous and rejected.
func (r RunRecord) validateSkippedWorkload(workload WorkloadResult) error {
	if len(workload.Samples) != 0 || !validSkipReason(workload.Skipped.Reason) {
		return errors.New("benchmark run contains an invalid workload")
	}
	if workload.Skipped.Evidence == "" {
		return errors.New("benchmark run contains an invalid workload")
	}
	if len(workload.Skipped.Evidence) > MaxWorkloadSkipEvidenceBytes || !utf8.ValidString(workload.Skipped.Evidence) {
		return errors.New("benchmark run contains an invalid workload")
	}
	return nil
}

// validateWorkloadSamples validates every sample of a non-skipped workload and
// accumulates request and reserved-token counts.
func (r RunRecord) validateWorkloadSamples(workload WorkloadResult, requests *int, reservedTokens *int) error {
	iterations := make(map[int]bool, len(workload.Samples))
	for _, sample := range workload.Samples {
		if err := r.validateSample(sample, iterations); err != nil {
			return err
		}
		if err := r.validateVisionSampleRequests(sample); err != nil {
			return err
		}
		iterations[sample.Iteration] = true
		if !validSampleDuration(sample.DurationMS) {
			return errors.New("benchmark run contains an invalid sample duration")
		}
		*requests += sample.RequestCount
		if err := r.validateRequests(sample.Requests, reservedTokens); err != nil {
			return err
		}
	}
	return nil
}

func (r RunRecord) validateVisionSampleRequests(sample SampleResult) error {
	if r.Requested.workloadMode() != WorkloadVision {
		return nil
	}
	if sample.RequestCount > 1 {
		return errors.New("vision sample exceeded its request limit")
	}
	for _, request := range sample.Requests {
		if request.RequestBytes > MaxVisionRequestBytes ||
			request.ResponseBytes > MaxVisionResponseBytes ||
			request.MaxTokens > MaxVisionOutputTokens {
			return errors.New("vision request exceeded a media workload limit")
		}
	}
	return nil
}

func validSampleDuration(duration *float64) bool {
	return duration == nil ||
		(!math.IsNaN(*duration) && !math.IsInf(*duration, 0) && *duration >= 0)
}

// validateSample validates a single sample's fields and request list. The iterations
// map tracks seen iteration indices to detect duplicates within a workload.
func (r RunRecord) validateSample(sample SampleResult, iterations map[int]bool) error {
	if sample.Iteration < 1 || sample.Iteration > r.Requested.Repetitions ||
		iterations[sample.Iteration] ||
		(sample.Status != SampleCompleted && sample.Status != SampleFailed && sample.Status != SampleCanceled) ||
		(sample.Correctness != CorrectnessPassed && sample.Correctness != CorrectnessFailed && sample.Correctness != CorrectnessNotEvaluated) ||
		sample.RequestCount != len(sample.Requests) || sample.RequestCount > 2 ||
		sample.InputBytes < 0 || sample.OutputBytes < 0 || !validErrorClass(sample.ErrorClass) ||
		!validInputDigest(sample.InputDigest) ||
		(r.Status == RunCompleted && sample.Status != SampleCompleted) {
		return errors.New("benchmark run contains an invalid sample")
	}
	if sample.DurationMS != nil && (math.IsNaN(*sample.DurationMS) || math.IsInf(*sample.DurationMS, 0) || *sample.DurationMS < 0) {
		return errors.New("benchmark run contains an invalid sample duration")
	}
	return nil
}

// validateRequests validates all request measurements in a sample and accumulates
// reserved tokens. It shares the same error identity as the original inline check.
func (r RunRecord) validateRequests(requests []RequestMeasurement, reservedTokens *int) error {
	for _, request := range requests {
		if !validRequestIdentity(request) || !validRequestMeasurements(request, r.Requested.MaxOutput) ||
			!validRequestTimings(request) || !validRequestCounters(request) || !validStreamTokenCounters(request) {
			return errors.New("benchmark run contains invalid request measurements")
		}
		*reservedTokens += request.MaxTokens
	}
	return nil
}

// validRequestIdentity checks the request identifier and transport status.
func validRequestIdentity(request RequestMeasurement) bool {
	return request.RequestID == "" || validRequestID(request.RequestID)
}

// validRequestMeasurements checks the byte and token counters of a request.
func validRequestMeasurements(request RequestMeasurement, maxOutput int) bool {
	return request.RequestBytes >= 0 && request.PromptBytes >= 0 && request.ResponseBytes >= 0 &&
		request.OutputBytes >= 0 && request.MaxTokens >= 1 && request.MaxTokens <= maxOutput &&
		validToolChoiceMode(request.ToolChoice)
}

// validRequestTimings checks the request timestamps and optional duration fields.
func validRequestTimings(request RequestMeasurement) bool {
	if request.StartedAt.IsZero() || (!request.EndedAt.IsZero() && request.EndedAt.Before(request.StartedAt)) {
		return false
	}
	return validOptionalDuration(request.ResponseStartMS) && validOptionalDuration(request.FirstOutputMS) &&
		validOptionalDuration(request.FirstReasoningMS) && validOptionalDuration(request.FirstAnswerMS) &&
		validOptionalDuration(request.StreamEndMS)
}

// validRequestCounters checks the enumerated status fields and optional token
// counters of a request.
func validRequestCounters(request RequestMeasurement) bool {
	if request.HTTPStatus != 0 && (request.HTTPStatus < 100 || request.HTTPStatus > 599) {
		return false
	}
	if !validErrorClass(request.ErrorClass) || !validDiagnosticState(request.DiagnosticState) {
		return false
	}
	if request.FinishReason != "" && (len(request.FinishReason) > 64 || !utf8.ValidString(request.FinishReason)) {
		return false
	}
	return request.DraftTokens == nil || *request.DraftTokens >= 0
}

// validStreamTokenCounters checks the optional streaming token counters of a
// request measurement.
func validStreamTokenCounters(request RequestMeasurement) bool {
	return (request.DraftAccepted == nil || *request.DraftAccepted >= 0) &&
		(request.StreamPromptTokens == nil || *request.StreamPromptTokens >= 0) &&
		(request.StreamCompletionTokens == nil || *request.StreamCompletionTokens >= 0)
}

func validOptionalDuration(value *float64) bool {
	return value == nil || (!math.IsNaN(*value) && !math.IsInf(*value, 0) && *value >= 0)
}

func (c RequestedConfiguration) Validate() error {
	timeBudget, timeErr := time.ParseDuration(c.TimeBudget)
	mode, modeErr := normalizeWorkloadMode(c.WorkloadMode)
	if modeErr != nil || !validWorkloadModeSettings(mode, c.Retrieval, c.StressAcknowledged, c.VisionUnknownAcknowledged) {
		return errors.New("invalid benchmark run configuration")
	}
	validRepetitions := c.Repetitions >= 1 && c.Repetitions <= MaxRepetitions
	if mode == WorkloadStress {
		validRepetitions = c.Repetitions == StressRepetitions
	} else if mode == WorkloadCacheSequence {
		validRepetitions = c.Repetitions == CacheSequenceRepetitions
	}
	if mode == WorkloadVision && c.MaxOutput > MaxVisionOutputTokens {
		return fmt.Errorf("vision workload output limit must not exceed %d tokens", MaxVisionOutputTokens)
	}
	if !validIdentifier(c.Backend) || !validIdentifier(c.Model) ||
		math.IsNaN(c.Temperature) || math.IsInf(c.Temperature, 0) ||
		c.Temperature < 0 || c.Temperature > 2 ||
		math.IsNaN(c.TopP) || math.IsInf(c.TopP, 0) ||
		c.TopP <= 0 || c.TopP > 1 ||
		c.MaxOutput < 1 || c.MaxOutput > MaxOutputTokens ||
		!validRepetitions ||
		c.Concurrency != RequiredConcurrency || c.TokenBudget < 1 ||
		c.TokenBudget > MaxTotalTokenBudget || timeErr != nil ||
		timeBudget <= 0 || timeBudget > MaxRunDuration || !validCacheState(c.CacheState) ||
		c.CacheEvidence != "declared_unverified" || c.Reasoning != "per_workload" {
		return errors.New("invalid benchmark run configuration")
	}
	if !validToolChoiceMode(c.ToolChoice) ||
		(c.ToolChoice != "" && mode != WorkloadStandard) {
		return errors.New("invalid tool choice")
	}
	return nil
}

// validWorkloadModeSettings checks mode-specific settings and stress consent.
func validWorkloadModeSettings(mode WorkloadMode, settings *RetrievalOptions, stressAcknowledged, visionUnknownAcknowledged bool) bool {
	switch mode {
	case WorkloadRetrieval:
		return settings != nil && settings.validate() == nil && !stressAcknowledged && !visionUnknownAcknowledged
	case WorkloadStress:
		return settings == nil && stressAcknowledged && !visionUnknownAcknowledged
	case WorkloadCacheSequence:
		return settings == nil && !stressAcknowledged && !visionUnknownAcknowledged
	case WorkloadVision:
		return settings == nil && !stressAcknowledged && visionUnknownAcknowledged
	case WorkloadStandard, WorkloadGeneration:
		return settings == nil && !stressAcknowledged && !visionUnknownAcknowledged
	default:
		return false
	}
}

func validIdentifier(value string) bool {
	if value == "" || len(value) > 256 || !utf8.ValidString(value) {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return false
		}
	}
	return true
}

func validModelObservation(observation *ModelObservation, backend, model string) bool {
	return observation != nil && observation.Identity.Valid() &&
		observation.Identity.BackendID == backend && observation.Identity.PublicID == model &&
		observation.State == "ready" && observation.ConfigState == "not_exposed_by_diagnostics_api" &&
		observation.Lifecycle != nil && observation.Lifecycle.Observed &&
		observation.Lifecycle.CurrentState == "ready" && observation.Lifecycle.ObservedAt != nil &&
		!observation.Lifecycle.ObservedAt.IsZero()
}

func validRequestID(value string) bool {
	return requestIDPattern.MatchString(value)
}

func validDiagnosticState(value string) bool {
	switch value {
	case "pending", "available", "request_id_unavailable", "history_unavailable",
		"unauthorized", "query_failed", "observation_unavailable":
		return true
	default:
		return false
	}
}

func validErrorClass(value string) bool {
	switch value {
	case "", "request_failed", "response_invalid", "request_budget_exhausted",
		"diagnostics_unavailable", "model_not_ready", "invalid_tool_call",
		"unexpected_tool_output", "correctness_mismatch", "numeric_validation_failed",
		"json_validation_failed", "inconsistent_record_group", "validation_response_too_large",
		"request_canceled", "request_timeout",
		"stream_error", "stream_incomplete", "stream_limit", "stream_failed":
		return true
	default:
		return false
	}
}

func validCacheState(state CacheState) bool {
	return state == CacheUnknown || state == CacheWarm || state == CacheCold
}

func validToolChoiceMode(mode ToolChoiceMode) bool {
	return mode.Valid()
}

// Valid reports whether a tool-choice value is omitted (server default) or
// one of the bounded OpenAI-compatible string modes supported by this client.
func (mode ToolChoiceMode) Valid() bool {
	return mode == "" || mode == ToolChoiceAuto || mode == ToolChoiceRequired || mode == ToolChoiceNone
}

// validSkipReason checks a workload skip reason against the closed enum.
func validSkipReason(reason SkipReason) bool {
	return reason == SkipReasonUnsupportedWorkload || reason == SkipReasonOperatorExcluded
}
