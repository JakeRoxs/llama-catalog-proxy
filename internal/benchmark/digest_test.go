package benchmark

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkloadInputDigestIsDeterministic(t *testing.T) {
	messages := []chatMessage{
		{Role: "user", Content: "Return exactly the literal text `>` and nothing else."},
	}
	first := workloadInputDigest(messages)
	second := workloadInputDigest(messages)
	if first != second || first == "" {
		t.Fatalf("digest not deterministic: %q vs %q", first, second)
	}
	if len(first) != 64 {
		t.Fatalf("digest length = %d, want 64", len(first))
	}
	if !validInputDigest(first) {
		t.Fatalf("digest %q failed shape validation", first)
	}
}

func TestWorkloadInputDigestChangesWithDifferentPromptContent(t *testing.T) {
	base := workloadInputDigest([]chatMessage{{Role: "user", Content: "Return exactly the literal text `>` and nothing else."}})
	other := workloadInputDigest([]chatMessage{{Role: "user", Content: "Return exactly the literal text `!` and nothing else."}})
	if other == base {
		t.Fatalf("different prompt content produced the same digest")
	}
	if workloadInputDigest([]chatMessage{{Role: "user", Content: "Return exactly the literal text `>` and nothing else."}}) != base {
		t.Fatalf("identical prompt content produced a different digest")
	}
}

func TestWorkloadInputDigestIsOrderSensitive(t *testing.T) {
	first := []chatMessage{
		{Role: "system", Content: "context"},
		{Role: "user", Content: "question"},
	}
	reordered := []chatMessage{first[1], first[0]}
	if workloadInputDigest(first) == workloadInputDigest(reordered) {
		t.Fatal("reordering messages did not change digest")
	}
}

func TestWorkloadInputDigestIsStableAcrossRepeatedConstruction(t *testing.T) {
	messages := []chatMessage{
		{
			Role: "user", Content: "Return exactly the literal text `>` and nothing else.",
			ToolCallID: "call-1",
			ToolCalls: []toolCall{{
				ID: "call-1", Type: "function",
				Function: toolFunction{Name: "search", Arguments: `{"q":"a"}`},
			}},
		},
	}
	digest := workloadInputDigest(messages)
	for i := 0; i < 50; i++ {
		if workloadInputDigest(messages) != digest {
			t.Fatalf("digest varied across identical message lists")
		}
	}
}

func TestWorkloadInputDigestExcludesToolRoundTripMessages(t *testing.T) {
	// The digest covers the first request's message list only. Tool round-trip
	// messages are model output, not workload input, so the runner must digest
	// the initial list before appending assistant/tool messages. This is the
	// end-to-end invariant asserted in TestRunPopulatesInputDigestOnAllSamples.
	promptOnly := []chatMessage{{Role: "user", Content: "Return exactly the literal text `>` and nothing else."}}
	withRoundTrip := append([]chatMessage{}, promptOnly...)
	withRoundTrip = append(withRoundTrip,
		chatMessage{Role: "assistant", ToolCalls: []toolCall{{ID: "call-1", Type: "function", Function: toolFunction{Name: "search", Arguments: `{"q":"a"}`}}}},
		chatMessage{Role: "tool", ToolCallID: "call-1", Content: "TOOL_ROUND_TRIP_OK"},
	)
	if workloadInputDigest(promptOnly) == workloadInputDigest(withRoundTrip) {
		t.Fatalf("digesting different message lists produced the same digest; canonical encoding is not field-sensitive")
	}
}

func TestWorkloadInputDigestHandlesEmptyAndUnicodeContent(t *testing.T) {
	if digest := workloadInputDigest(nil); digest == "" || !validInputDigest(digest) {
		t.Fatalf("empty message list produced an invalid digest")
	}
	if digest := workloadInputDigest([]chatMessage{{Role: "user", Content: ""}}); digest == "" || !validInputDigest(digest) {
		t.Fatalf("empty content produced an invalid digest")
	}
	if digest := workloadInputDigest([]chatMessage{{Role: "user", Content: "Ünicode prömpt: 日本語 — émoji 🚀"}}); digest == "" || !validInputDigest(digest) {
		t.Fatalf("unicode prompt produced an invalid digest")
	}
}

func TestValidInputDigestRejectsMalformedValues(t *testing.T) {
	if !validInputDigest(strings.Repeat("0", 64)) {
		t.Fatalf("valid 64-char lowercase hex digest rejected")
	}
	if !validInputDigest("") {
		// Empty is valid: legacy reports omit the field entirely.
		t.Fatalf("empty digest rejected")
	}
	cases := []string{
		strings.Repeat("0", 63),        // too short
		strings.Repeat("0", 65),        // too long
		"A" + strings.Repeat("0", 63),  // uppercase hex
		"g" + strings.Repeat("0", 63),  // non-hex character
		"0x" + strings.Repeat("0", 62), // non-hex prefix
		" " + strings.Repeat("0", 63),  // leading whitespace
		strings.Repeat("0", 64) + "x",  // trailing garbage
	}
	for _, value := range cases {
		if validInputDigest(value) {
			t.Fatalf("malformed digest %q accepted", value)
		}
	}
}

func TestRunRecordValidatesWithAndWithoutInputDigest(t *testing.T) {
	digest := workloadInputDigest([]chatMessage{
		{Role: "user", Content: "Return exactly the literal text `>` and nothing else."},
	})
	record := comparisonRun("bench-00000000000000000000000000000001", 100, CorrectnessPassed, 0.5, 8000)
	record.Workloads[0].Samples[0].InputDigest = digest
	if err := record.Validate(); err != nil {
		t.Fatalf("record with populated digest failed validation: %v", err)
	}
	// Legacy reports omit the field entirely; validation must still pass.
	record.Workloads[0].Samples[0].InputDigest = ""
	if err := record.Validate(); err != nil {
		t.Fatalf("legacy record without digest failed validation: %v", err)
	}
	// Any non-empty value must be a well-formed 64-char lowercase hex digest.
	record.Workloads[0].Samples[0].InputDigest = "deadbeef"
	if err := record.Validate(); err == nil {
		t.Fatalf("malformed digest accepted")
	}
}

func TestRunRecordRoundTripPreservesDigestAndExcludesPromptContent(t *testing.T) {
	dir := t.TempDir()
	digest := workloadInputDigest([]chatMessage{
		{Role: "user", Content: "Return exactly the literal text `>` and nothing else."},
	})
	record := comparisonRun("bench-00000000000000000000000000000001", 100, CorrectnessPassed, 0.5, 8000)
	record.Workloads[0].Samples[0].InputDigest = digest
	if _, err := WriteRun(dir, record); err != nil {
		t.Fatalf("WriteRun failed: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, record.RunID+".json"))
	if err != nil {
		t.Fatalf("report not written: %v", err)
	}
	if strings.Contains(string(raw), "literal text") || strings.Contains(string(raw), "Return exactly") {
		t.Fatalf("workload prompt content persisted in report")
	}
	if !strings.Contains(string(raw), `"input_digest"`) {
		t.Fatalf("input_digest field missing from serialized report")
	}
	decoded, err := ReadRun(dir, record.RunID)
	if err != nil {
		t.Fatalf("ReadRun failed: %v", err)
	}
	if decoded.Workloads[0].Samples[0].InputDigest != digest {
		t.Fatalf("digest changed across round trip: %q vs %q", decoded.Workloads[0].Samples[0].InputDigest, digest)
	}
	if err := decoded.Validate(); err != nil {
		t.Fatalf("decoded record failed validation: %v", err)
	}
}

func TestRunRecordJSONOmitsEmptyInputDigest(t *testing.T) {
	record := comparisonRun("bench-00000000000000000000000000000001", 100, CorrectnessPassed, 0.5, 8000)
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if strings.Contains(string(raw), "input_digest") {
		t.Fatalf("empty digest serialized despite omitempty")
	}
	record.Workloads[0].Samples[0].InputDigest = strings.Repeat("0", 64)
	raw, err = json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if !strings.Contains(string(raw), `"input_digest":"0000000000000000000000000000000000000000000000000000000000000000"`) {
		t.Fatalf("populated digest missing from serialized report")
	}
}

func TestRetrievalPerIterationDigestsDiffer(t *testing.T) {
	// Retrieval mode generates a distinct deterministic prompt per iteration.
	// Each iteration's prompt digest must therefore differ; a single
	// whole-workload digest would mask this.
	settings := RetrievalOptions{Corpus: "technical", TargetTokens: 8, Seed: 42, Position: 0.5}
	digests := make([]string, 0, 3)
	for iteration := 1; iteration <= 3; iteration++ {
		prompt, needle := buildRetrievalPrompt(settings, iteration)
		if needle == "" {
			t.Fatalf("iteration %d produced no needle", iteration)
		}
		digest := workloadInputDigest([]chatMessage{{Role: "user", Content: prompt}})
		if digest == "" || !validInputDigest(digest) {
			t.Fatalf("iteration %d digest invalid", iteration)
		}
		digests = append(digests, digest)
	}
	seen := make(map[string]bool, len(digests))
	for _, digest := range digests {
		if seen[digest] {
			t.Fatalf("repeated digest across distinct retrieval iterations")
		}
		seen[digest] = true
	}
}

func TestRunPopulatesInputDigestFromFirstRequestOnly(t *testing.T) {
	server := newFakeProxy(t, false)
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0
	if _, err := client.ObserveReadyModel(context.Background(), "default", "test-model"); err != nil {
		t.Fatalf("model preflight failed: %v", err)
	}
	record, err := Run(context.Background(), testRunOptions(client))
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]syntheticWorkload, len(syntheticWorkloads))
	for _, workload := range syntheticWorkloads {
		byName[workload.Name] = workload
	}
	for _, workload := range record.Workloads {
		if workload.Skipped != nil {
			continue
		}
		spec, ok := byName[workload.Name]
		if !ok {
			t.Fatalf("unknown workload %q", workload.Name)
		}
		// The digest must cover the first request's message list only, before
		// any assistant/tool round-trip messages are appended.
		_, firstRequestMessages := newSampleAndMessages(spec, 1)
		expected := workloadInputDigest(firstRequestMessages)
		for _, sample := range workload.Samples {
			if sample.InputDigest != expected {
				t.Fatalf("workload %s sample %d digest %q, want first-request digest %q",
					workload.Name, sample.Iteration, sample.InputDigest, expected)
			}
		}
	}
	if err := record.Validate(); err != nil {
		t.Fatalf("record from Run failed validation: %v", err)
	}
}
