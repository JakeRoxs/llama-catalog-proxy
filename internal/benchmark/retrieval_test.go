package benchmark

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/correlation"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modeldiagnostics"
)

var retrievalNeedlePattern = regexp.MustCompile(`SYNTH-\d{10}-ZXQ`)

func retrievalTestOptions(settings RetrievalOptions) RunOptions {
	return RunOptions{
		Backend:           "default",
		Model:             "test-model",
		Temperature:       0,
		TopP:              1,
		MaxOutput:         64,
		Repetitions:       1,
		CacheState:        CacheUnknown,
		TimeBudget:        20 * time.Second,
		TokenBudget:       4096,
		AllowInterference: true,
		WorkloadMode:      WorkloadRetrieval,
		Retrieval:         &settings,
	}
}

func validRetrievalSettings() RetrievalOptions {
	return RetrievalOptions{Seed: 42, Corpus: "repetitive", TargetTokens: 256, Position: 0.5}
}

func TestRetrievalPromptGenerationIsDeterministic(t *testing.T) {
	settings := validRetrievalSettings()
	firstPrompt, firstNeedle := buildRetrievalPrompt(settings, 1)
	secondPrompt, secondNeedle := buildRetrievalPrompt(settings, 1)
	if firstPrompt != secondPrompt || firstNeedle != secondNeedle {
		t.Fatal("retrieval prompt generation is not deterministic")
	}
	if !strings.Contains(firstPrompt, firstNeedle) {
		t.Fatal("needle is missing from the generated prompt")
	}
	otherPrompt, otherNeedle := buildRetrievalPrompt(settings, 2)
	if otherPrompt == firstPrompt || otherNeedle == firstNeedle {
		t.Fatal("retrieval iterations must derive distinct tasks")
	}
	if !strings.Contains(otherPrompt, otherNeedle) {
		t.Fatal("iteration 2 needle is missing from its prompt")
	}
	otherSettings := settings
	otherSettings.Seed = 43
	seedPrompt, _ := buildRetrievalPrompt(otherSettings, 1)
	if seedPrompt == firstPrompt {
		t.Fatal("different seeds must produce different prompts")
	}
}

func TestRetrievalOptionsBoundsAreEnforced(t *testing.T) {
	for name, mutate := range map[string]func(*RetrievalOptions){
		"seed":     func(r *RetrievalOptions) { r.Seed = -1 },
		"corpus":   func(r *RetrievalOptions) { r.Corpus = "unknown" },
		"target":   func(r *RetrievalOptions) { r.TargetTokens = MaxRetrievalTargetTokens + 1 },
		"position": func(r *RetrievalOptions) { r.Position = 1.5 },
		"ceiling":  func(r *RetrievalOptions) { r.MaxRequestBytes = MaxRetrievalRequestBytes + 1 },
	} {
		settings := validRetrievalSettings()
		mutate(&settings)
		if err := settings.validate(); err == nil {
			t.Errorf("%s out-of-range settings were accepted", name)
		}
	}
	valid := validRetrievalSettings()
	if err := valid.validate(); err != nil {
		t.Fatalf("valid settings rejected: %v", err)
	}
	var missing *RetrievalOptions
	if err := missing.validate(); err == nil {
		t.Fatal("nil retrieval settings were accepted")
	}
}

func TestRetrievalModeRequiresSettingsAndStandardRejectsThem(t *testing.T) {
	server := newFakeProxy(t, false)
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	options := retrievalTestOptions(validRetrievalSettings())
	options.Retrieval = nil
	if _, err := requestedConfiguration(options); err == nil {
		t.Fatal("retrieval mode without settings was accepted")
	}
	standard := testRunOptions(client)
	standard.Retrieval = &RetrievalOptions{}
	if _, err := requestedConfiguration(standard); err == nil {
		t.Fatal("standard mode with retrieval settings was accepted")
	}
	options.WorkloadMode = "bogus"
	if _, err := requestedConfiguration(options); err == nil {
		t.Fatal("unknown workload mode was accepted")
	}
}

func TestRetrievalRunExecutesBoundedCorrectWorkload(t *testing.T) {
	server := newFakeProxy(t, false)
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0
	options := retrievalTestOptions(validRetrievalSettings())
	options.Client = client
	record, err := Run(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	assertRetrievalRunRecord(t, record)
	assertRetrievalReportRedacted(t, record)
	assertRetrievalRunRoundTrip(t, record)
}

func assertNoPrivateTextInReport(t *testing.T, encoded []byte, label string) {
	t.Helper()
	for _, privateText := range []string{generationPrompt, "GENERATION_RESPONSE_PRIVATE_SENTINEL"} {
		if strings.Contains(string(encoded), privateText) {
			t.Fatalf("%s report persisted private text %q", label, privateText)
		}
	}
}

func assertGenerationSampleEvidence(t *testing.T, sample SampleResult) {
	t.Helper()
	observation := sample.Requests[0].ProxyObservation
	if observation == nil || observation.PredictedN == nil || observation.PredictedMS == nil ||
		observation.FirstOutputMs == nil {
		t.Fatalf("generation request lacks available proxy timing evidence: %+v", observation)
	}
}

func assertCacheSequenceSampleOrdering(t *testing.T, workload WorkloadResult) {
	t.Helper()
	for i, sample := range workload.Samples {
		if sample.Iteration != i+1 || sample.RequestCount != 1 || len(sample.Requests) != 1 {
			t.Fatalf("sequence sample %d out of order or invalid: %+v", i, sample)
		}
		if got := sample.Requests[0].ProxyObservation.CachedTokens; got == nil || *got != int64(i+1) {
			t.Fatalf("sample %d cached-token observation = %v, want %d", i+1, got, i+1)
		}
	}
}

func TestGenerationRunUsesBoundedOutputAndComparesObservedMetrics(t *testing.T) {
	server := newFakeProxy(t, false)
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0
	options := testRunOptions(client)
	options.WorkloadMode = WorkloadGeneration
	options.MaxOutput = MaxOutputTokens

	baseline, err := Run(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := Run(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	if baseline.Status != RunCompleted || len(baseline.Workloads) != 1 {
		t.Fatalf("baseline status/workloads = %s/%d", baseline.Status, len(baseline.Workloads))
	}
	workload := baseline.Workloads[0]
	if workload.Name != generationWorkloadName ||
		workload.Category != generationWorkloadCategory ||
		workload.Version != GenerationWorkloadVersion {
		t.Fatalf("generation workload identity = %+v", workload)
	}
	if len(workload.Samples) != 1 {
		t.Fatalf("generation samples = %d, want 1", len(workload.Samples))
	}
	sample := workload.Samples[0]
	if sample.Status != SampleCompleted || sample.Correctness != CorrectnessNotEvaluated {
		t.Fatalf("generation sample status/correctness = %s/%s", sample.Status, sample.Correctness)
	}
	if sample.RequestCount != 1 || sample.Requests[0].MaxTokens != MaxOutputTokens ||
		baseline.OutputTokensReserved != MaxOutputTokens {
		t.Fatalf("generation output bounds were not applied: %+v", sample)
	}
	assertGenerationSampleEvidence(t, sample)
	encoded, err := json.Marshal(baseline)
	if err != nil {
		t.Fatal(err)
	}
	assertNoPrivateTextInReport(t, encoded, "generation")

	comparison, err := Compare(baseline, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if comparison.WorkloadMode != WorkloadGeneration || len(comparison.Workloads) != 1 {
		t.Fatalf("generation comparison = %+v", comparison)
	}
	metrics := make(map[string]bool)
	for _, metric := range comparison.Workloads[0].Metrics {
		metrics[metric.Name] = true
	}
	if !metrics["decode_tokens_per_second"] || !metrics["first_output_ms"] {
		t.Fatalf("generation comparison omitted observed metrics: %v", metrics)
	}
}

func TestStressRunRequiresGateAndKeepsExistingBounds(t *testing.T) {
	server := newFakeProxy(t, false)
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0

	ungated := testRunOptions(client)
	ungated.WorkloadMode = WorkloadStress
	ungated.Repetitions = StressRepetitions
	if _, err := Run(context.Background(), ungated); err == nil ||
		!strings.Contains(err.Error(), "stress-load acknowledgement") {
		t.Fatalf("ungated stress run error = %v", err)
	}

	options := testRunOptions(client)
	options.WorkloadMode = WorkloadStress
	options.Repetitions = StressRepetitions
	options.AllowStressWorkload = true
	options.MaxOutput = MaxOutputTokens
	record, err := Run(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	if record.Status != RunCompleted || record.Requested.WorkloadMode != WorkloadStress ||
		!record.Requested.StressAcknowledged || record.Requested.Repetitions != StressRepetitions ||
		record.Requested.Concurrency != RequiredConcurrency {
		t.Fatalf("stress run profile/config = %s/%+v", record.Status, record.Requested)
	}
	workload := record.Workloads[0]
	if workload.Name != stressWorkloadName || workload.Version != StressWorkloadVersion ||
		len(workload.Samples) != StressRepetitions || record.OutputTokensReserved != StressRepetitions*MaxOutputTokens {
		t.Fatalf("stress workload identity/budget = %+v reserved=%d", workload, record.OutputTokensReserved)
	}
	for _, sample := range workload.Samples {
		if sample.Status != SampleCompleted || sample.Correctness != CorrectnessNotEvaluated ||
			sample.RequestCount != 1 || sample.Requests[0].MaxTokens > MaxOutputTokens {
			t.Fatalf("stress sample exceeded its execution contract: %+v", sample)
		}
	}

	assertStressComparisonRules(t, client, record)
	assertNoPrivateTextInReport(t, mustMarshal(t, record), "stress")
}

func assertStressComparisonRules(t *testing.T, client *APIClient, record RunRecord) {
	t.Helper()
	generationOptions := testRunOptions(client)
	generationOptions.WorkloadMode = WorkloadGeneration
	generation, err := Run(context.Background(), generationOptions)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Compare(record, generation); err == nil ||
		!strings.Contains(err.Error(), "different workload modes") {
		t.Fatalf("stress/generation comparison error = %v", err)
	}

	compatible := record
	compatible.RunID = "bench-00000000000000000000000000000041"
	if _, err := Compare(record, compatible); err != nil {
		t.Fatalf("compatible stress comparison failed: %v", err)
	}
	assertStressStreamingMismatch(t, record, compatible)
	assertStressVersionMismatch(t, record, compatible)
}

func assertStressStreamingMismatch(t *testing.T, record, compatible RunRecord) {
	t.Helper()
	differentStreamMode := compatible
	differentStreamMode.Requested.Streaming = true
	if _, err := Compare(record, differentStreamMode); err == nil ||
		!strings.Contains(err.Error(), "different streaming request modes") {
		t.Fatalf("streaming mismatch comparison error = %v", err)
	}
}

func assertStressVersionMismatch(t *testing.T, record, compatible RunRecord) {
	t.Helper()
	incompatibleVersion := compatible
	incompatibleVersion.Workloads = append([]WorkloadResult(nil), compatible.Workloads...)
	incompatibleVersion.Workloads[0].Version = "stress-generation-unsupported"
	if _, err := Compare(record, incompatibleVersion); err == nil {
		t.Fatal("stress comparison accepted an unsupported profile version")
	}
}

func mustMarshal(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestCacheSequencePreservesOrderedOptionalCacheObservations(t *testing.T) {
	handler := fakeProxyHandler(t, false)
	state := handler.(*fakeProxyState)
	state.includeCachedTokens = true
	server := httptest.NewServer(handler)
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0
	options := testRunOptions(client)
	options.WorkloadMode = WorkloadCacheSequence
	options.Repetitions = CacheSequenceRepetitions
	options.CacheState = CacheUnknown
	record, err := Run(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	if record.Status != RunCompleted || record.Requested.WorkloadMode != WorkloadCacheSequence ||
		record.Requested.CacheState != CacheUnknown || record.Requested.CacheEvidence != "declared_unverified" {
		t.Fatalf("cache sequence run metadata = %s/%+v", record.Status, record.Requested)
	}
	workload := record.Workloads[0]
	if workload.Name != cacheSequenceWorkloadName || workload.Version != CacheSequenceWorkloadVersion ||
		len(workload.Samples) != CacheSequenceRepetitions {
		t.Fatalf("cache sequence workload = %+v", workload)
	}
	assertCacheSequenceSampleOrdering(t, workload)

	candidate := record
	candidate.RunID = "bench-00000000000000000000000000000042"
	comparison, err := Compare(record, candidate)
	if err != nil {
		t.Fatalf("compatible cache-sequence comparison failed: %v", err)
	}
	if comparison.WorkloadMode != WorkloadCacheSequence || len(comparison.Workloads) != 1 {
		t.Fatalf("cache-sequence comparison = %+v", comparison)
	}
	if _, err := Compare(record, comparisonRun("bench-00000000000000000000000000000043", 10, CorrectnessPassed, 0.5, 7000)); err == nil {
		t.Fatal("cache-sequence comparison accepted a standard-mode run")
	}

	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	assertNoPrivateTextInReport(t, encoded, "cache-sequence")
}

func TestCacheSequenceKeepsMissingCacheEvidenceUnknown(t *testing.T) {
	server := newFakeProxy(t, false)
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0
	options := testRunOptions(client)
	options.WorkloadMode = WorkloadCacheSequence
	options.Repetitions = CacheSequenceRepetitions
	record, err := Run(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	for _, sample := range record.Workloads[0].Samples {
		observation := sample.Requests[0].ProxyObservation
		if observation == nil || observation.CachedTokens != nil {
			t.Fatalf("missing cached-token evidence was inferred: %+v", observation)
		}
	}
}

// assertRetrievalRunRecord validates status, workload identity, correctness,
// request bounds, and reported limitations for a completed retrieval run.
func assertRetrievalRunRecord(t *testing.T, record RunRecord) {
	if record.Status != RunCompleted || len(record.Workloads) != 1 {
		t.Fatalf("status/workloads = %s/%d", record.Status, len(record.Workloads))
	}
	workload := record.Workloads[0]
	if workload.Name != retrievalWorkloadName || workload.Version != RetrievalWorkloadVersion {
		t.Fatalf("workload identity = %s/%s", workload.Name, workload.Version)
	}
	if len(workload.Samples) != 1 || workload.Samples[0].Correctness != CorrectnessPassed {
		t.Fatalf("retrieval correctness = %+v", workload.Samples)
	}
	if workload.Samples[0].RequestCount != 1 {
		t.Fatalf("request count = %d", workload.Samples[0].RequestCount)
	}
	if record.OutputTokensReserved != 64 {
		t.Fatalf("reserved tokens = %d", record.OutputTokensReserved)
	}
	assertTokenizerLimitationReported(t, record)
}

func assertTokenizerLimitationReported(t *testing.T, record RunRecord) {
	for _, limitation := range record.Limitations {
		if strings.Contains(limitation, "no tokenizer route") {
			return
		}
	}
	t.Fatalf("tokenizer limitation missing: %v", record.Limitations)
}

// assertRetrievalReportRedacted ensures prompt content is not persisted.
// The generated prompt, archive, needle, and answer must not be persisted.
func assertRetrievalReportRedacted(t *testing.T, record RunRecord) {
	report, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(report), "SYNTH-") || strings.Contains(string(report), "<ARCHIVE>") {
		t.Fatal("retrieval report persisted prompt content")
	}
}

func assertRetrievalRunRoundTrip(t *testing.T, record RunRecord) {
	directory := filepath.Join(t.TempDir(), "runs")
	if _, err := WriteRun(directory, record); err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadRun(directory, record.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.RunID != record.RunID {
		t.Fatalf("ReadRun = %q, %v", loaded.RunID, err)
	}
}

func TestRetrievalRunCancellationProducesValidReport(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(fakeProxyHandler(t, true, started, release))
	defer server.Close()
	defer close(release)
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	options := retrievalTestOptions(validRetrievalSettings())
	options.Client = client
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, options)
		done <- err
	}()
	select {
	case <-started:
		cancel()
	case <-time.After(5 * time.Second):
		t.Fatal("retrieval request did not start")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCompareRetrievalRunsRequireMatchingModeAndSettings(t *testing.T) {
	baseline := retrievalComparisonRun("bench-00000000000000000000000000000001")
	candidate := retrievalComparisonRun("bench-00000000000000000000000000000002")
	report, err := Compare(baseline, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Workloads) != 1 || report.WorkloadMode != WorkloadRetrieval {
		t.Fatalf("comparison = %+v", report)
	}
	if _, err := WriteComparison(t.TempDir(), report); err != nil {
		t.Fatalf("persist retrieval comparison: %v", err)
	}
	divergent := retrievalComparisonRun("bench-00000000000000000000000000000003")
	divergent.Requested.Retrieval.Seed = 43
	if _, err := Compare(baseline, divergent); err == nil {
		t.Fatal("divergent retrieval settings were compared")
	}
	differentSampling := retrievalComparisonRun("bench-00000000000000000000000000000005")
	differentSampling.Requested.Temperature = 0.2
	if _, err := Compare(baseline, differentSampling); err == nil {
		t.Fatal("retrieval runs with different sampling settings were compared")
	}
	differentCache := retrievalComparisonRun("bench-00000000000000000000000000000006")
	differentCache.Requested.CacheState = CacheCold
	if _, err := Compare(baseline, differentCache); err == nil {
		t.Fatal("retrieval runs with different cache evidence were compared")
	}
	standard := comparisonRun("bench-00000000000000000000000000000004", 100, CorrectnessPassed, 0.5, 8000)
	if _, err := Compare(baseline, standard); err == nil {
		t.Fatal("mixed-mode comparison was accepted")
	}
	if _, err := Compare(standard, baseline); err == nil {
		t.Fatal("mixed-mode comparison was accepted")
	}
}

// retrievalComparisonRun builds a valid completed retrieval run record.
func retrievalComparisonRun(id string) RunRecord {
	settings := validRetrievalSettings()
	now := time.Now().UTC()
	config := RequestedConfiguration{
		Backend: "default", Model: "test-model", Temperature: 0, TopP: 1,
		MaxOutput: 64, Reasoning: "per_workload", CacheState: CacheUnknown,
		CacheEvidence: "declared_unverified", Repetitions: 1,
		Concurrency: 1, TimeBudget: "1m0s", TokenBudget: 4096,
		WorkloadMode: WorkloadRetrieval, Retrieval: &settings,
	}
	if err := config.Validate(); err != nil {
		panic(err)
	}
	ready := &ModelObservation{
		State: "ready", Identity: modeldiagnostics.ModelIdentity{
			PublicID: "test-model", BackendID: "default", LocalID: "test-model",
		},
		Lifecycle: &modeldiagnostics.ModelLifecycleSnapshot{
			CurrentState: "ready", Observed: true, ObservedAt: timePointer(now),
		},
		ConfigState: "not_exposed_by_diagnostics_api",
	}
	record := RunRecord{
		SchemaVersion:   SchemaVersion,
		RunID:           id,
		WorkloadVersion: WorkloadVersion,
		StartedAt:       now,
		CompletedAt:     now.Add(time.Second),
		Status:          RunCompleted,
		Requested:       config,
		ModelBefore:     ready,
		ModelAfter:      ready,
		Workloads: []WorkloadResult{{
			Name: retrievalWorkloadName, Category: retrievalWorkloadCategory,
			Version: RetrievalWorkloadVersion,
			Samples: []SampleResult{{
				Iteration: 1, Status: SampleCompleted, Correctness: CorrectnessPassed,
				DurationMS: floatPointer(100), RequestCount: 1, InputBytes: 1024, OutputBytes: 20,
				Requests: []RequestMeasurement{{
					StartedAt: now, EndedAt: now.Add(time.Millisecond), HTTPStatus: 200,
					RequestBytes: 2048, PromptBytes: 1024, ResponseBytes: 30, OutputBytes: 20,
					MaxTokens: 1, DiagnosticState: "available",
					ProxyObservation: &correlation.ProxyObservation{
						TransportOutcome: "returned", GenerationOutcome: "completed",
					},
				}},
			}},
		}},
		Limitations: []string{},
	}
	record.OutputTokensReserved = 1
	return record
}
