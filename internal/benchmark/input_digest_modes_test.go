package benchmark

// End-to-end coverage proving sample input digests are populated for
// non-standard workload modes. digest_test.go covers digest format, legacy
// compatibility, standard-run population, and helper-level retrieval
// distinction; this file proves the same invariant through Run() and the
// fake proxy backend. No prompt text is persisted and no external model is
// required; every request is answered by the in-process fake proxy.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestGenerationModeInputDigestIsPopulatedAndStable(t *testing.T) {
	record := runModeDigestRun(t, func(options *RunOptions) {
		options.WorkloadMode = WorkloadGeneration
		options.Repetitions = 2
	})
	workload := singleCompletedWorkload(t, record, 2)
	// The generation prompt is fixed and versioned, so every sample of the
	// run must carry the same populated digest. Determinism across separate
	// Run() invocations is covered at helper level in digest_test.go.
	assertSampleDigestMatches(t, workload.Name, workload.Samples,
		[]chatMessage{{Role: "user", Content: generationPrompt}})
}

func TestRetrievalModeInputDigestDiffersAcrossIterations(t *testing.T) {
	settings := validRetrievalSettings()
	record := runModeDigestRun(t, func(options *RunOptions) {
		options.WorkloadMode = WorkloadRetrieval
		options.Repetitions = 3
		options.Retrieval = &settings
	})
	workload := singleCompletedWorkload(t, record, 3)
	seen := make(map[string]bool, len(workload.Samples))
	for _, sample := range workload.Samples {
		// Each iteration derives a distinct deterministic prompt; the record
		// digest must match the prompt actually sent, and no two iterations
		// may share a digest.
		prompt, _ := buildRetrievalPrompt(settings, sample.Iteration)
		assertSampleDigestMatches(t, workload.Name, []SampleResult{sample},
			[]chatMessage{{Role: "user", Content: prompt}})
		if seen[sample.InputDigest] {
			t.Fatalf("retrieval iterations %d and a previous iteration share digest %q",
				sample.Iteration, sample.InputDigest)
		}
		seen[sample.InputDigest] = true
	}
}

func TestStressModeInputDigestPopulatedRepeatedGeneration(t *testing.T) {
	record := runModeDigestRun(t, func(options *RunOptions) {
		options.WorkloadMode = WorkloadStress
		options.Repetitions = StressRepetitions
		options.AllowStressWorkload = true
	})
	workload := singleCompletedWorkload(t, record, StressRepetitions)
	// The stress profile repeats the fixed generation prompt; all sixteen
	// samples must carry the same valid digest.
	assertSampleDigestMatches(t, workload.Name, workload.Samples,
		[]chatMessage{{Role: "user", Content: generationPrompt}})
}

func TestCacheSequenceModeInputDigestPopulatedAcrossSequence(t *testing.T) {
	record := runModeDigestRun(t, func(options *RunOptions) {
		options.WorkloadMode = WorkloadCacheSequence
		options.Repetitions = CacheSequenceRepetitions
	})
	workload := singleCompletedWorkload(t, record, CacheSequenceRepetitions)
	// The cache-observation sequence repeats the fixed generation prompt in
	// order; every sample must carry the same valid digest.
	assertSampleDigestMatches(t, workload.Name, workload.Samples,
		[]chatMessage{{Role: "user", Content: generationPrompt}})
}

// runModeDigestRun executes a bounded Run() against the fake proxy backend.
// Existing output and request limits are preserved: MaxOutput stays 64, the
// token budget is unchanged, and the workload mode's fixed repetition count
// is honored by the mutate callback.
func runModeDigestRun(t *testing.T, mutate func(*RunOptions)) RunRecord {
	t.Helper()
	server := newFakeProxy(t, false)
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0
	options := testRunOptions(client)
	if mutate != nil {
		mutate(&options)
	}
	record, err := Run(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	assertNoPromptContentPersisted(t, record)
	return record
}

func singleCompletedWorkload(t *testing.T, record RunRecord, wantSamples int) WorkloadResult {
	t.Helper()
	if record.Status != RunCompleted || len(record.Workloads) != 1 {
		t.Fatalf("status/workloads = %s/%d", record.Status, len(record.Workloads))
	}
	workload := record.Workloads[0]
	if len(workload.Samples) != wantSamples {
		t.Fatalf("workload %q samples = %d, want %d", workload.Name, len(workload.Samples), wantSamples)
	}
	for _, sample := range workload.Samples {
		if sample.Status != SampleCompleted {
			t.Fatalf("workload %q sample %d status = %s", workload.Name, sample.Iteration, sample.Status)
		}
	}
	return workload
}

// assertSampleDigestMatches verifies each sample carries a populated,
// well-formed digest equal to the canonical digest of the messages sent.
func assertSampleDigestMatches(t *testing.T, workloadName string, samples []SampleResult, messages []chatMessage) {
	t.Helper()
	expected := workloadInputDigest(messages)
	for _, sample := range samples {
		if sample.InputDigest == "" {
			t.Fatalf("workload %q sample %d: input digest empty", workloadName, sample.Iteration)
		}
		if len(sample.InputDigest) != 64 || !validInputDigest(sample.InputDigest) {
			t.Fatalf("workload %q sample %d: malformed digest %q", workloadName, sample.Iteration, sample.InputDigest)
		}
		if sample.InputDigest != expected {
			t.Fatalf("workload %q sample %d: digest %q, want %q",
				workloadName, sample.Iteration, sample.InputDigest, expected)
		}
	}
}

// assertNoPromptContentPersisted ensures no workload prompt material leaks
// into the serialized report. Digests are hex and cannot collide with these
// sentinels.
func assertNoPromptContentPersisted(t *testing.T, record RunRecord) {
	t.Helper()
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	for _, sentinel := range []string{"SYNTH-", "<ARCHIVE>", generationPrompt, "GENERATION_RESPONSE_PRIVATE_SENTINEL"} {
		if strings.Contains(string(encoded), sentinel) {
			t.Fatalf("report persisted prompt content %q", sentinel)
		}
	}
}
