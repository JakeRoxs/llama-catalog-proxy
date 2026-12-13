package benchmark

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestToolChoiceIsTypedAndLimitedToStandardMode(t *testing.T) {
	for _, choice := range []ToolChoiceMode{ToolChoiceAuto, ToolChoiceRequired, ToolChoiceNone} {
		options := testRunOptions(&APIClient{})
		options.ToolChoice = choice
		config, err := requestedConfiguration(options)
		if err != nil || config.ToolChoice != choice {
			t.Fatalf("choice %q config=%+v err=%v", choice, config, err)
		}
	}

	options := testRunOptions(&APIClient{})
	options.ToolChoice = "arbitrary-tool"
	if _, err := requestedConfiguration(options); err == nil {
		t.Fatal("accepted an unsupported tool choice")
	}
	options.ToolChoice = ToolChoiceRequired
	options.WorkloadMode = WorkloadGeneration
	if _, err := requestedConfiguration(options); err == nil {
		t.Fatal("accepted tool choice outside standard mode")
	}
}

func TestToolChoiceIsAddedOnlyToToolRequests(t *testing.T) {
	config := RequestedConfiguration{Temperature: 0, TopP: 1, ToolChoice: ToolChoiceRequired}
	workload := syntheticWorkload{Name: "tool_round_trip"}
	messages := []chatMessage{{Role: "user", Content: "call tool"}}
	body, err := json.Marshal(chatRequestBody(config, "m", messages, workload, 8, true))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"tool_choice":"required"`) {
		t.Fatalf("tool request omitted explicit choice: %s", body)
	}
	body, err = json.Marshal(chatRequestBody(config, "m", messages, workload, 8, false))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), `"tool_choice"`) {
		t.Fatalf("non-tool request included tool choice: %s", body)
	}
	config.ToolChoice = ""
	body, err = json.Marshal(chatRequestBody(config, "m", messages, workload, 8, true))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), `"tool_choice"`) {
		t.Fatalf("server-default request included a tool-choice override: %s", body)
	}
}

func TestRunPersistsToolChoiceOnlyOnToolRoundTripRequest(t *testing.T) {
	server := newFakeProxy(t, false)
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	options := testRunOptions(client)
	options.ToolChoice = ToolChoiceRequired
	record, err := Run(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	for _, workload := range record.Workloads {
		for _, sample := range workload.Samples {
			assertToolChoiceRequestEvidence(t, workload, sample)
		}
	}
}

func assertToolChoiceRequestEvidence(t *testing.T, workload WorkloadResult, sample SampleResult) {
	t.Helper()
	if workload.Name == "tool_round_trip" {
		if len(sample.Requests) == 0 || sample.Requests[0].ToolChoice != ToolChoiceRequired {
			t.Fatalf("tool request choice = %+v", sample.Requests)
		}
		if len(sample.Requests) > 1 && sample.Requests[1].ToolChoice != "" {
			t.Fatalf("tool follow-up request unexpectedly declared a choice = %q", sample.Requests[1].ToolChoice)
		}
		return
	}
	for _, request := range sample.Requests {
		if request.ToolChoice != "" {
			t.Fatalf("non-tool workload %q recorded tool choice %q", workload.Name, request.ToolChoice)
		}
	}
}

func TestCompareRejectsDifferentToolChoiceAndReservationBudget(t *testing.T) {
	baseline := comparisonRun("bench-00000000000000000000000000000011", 100, CorrectnessPassed, 0.5, 8000)
	candidate := comparisonRun("bench-00000000000000000000000000000012", 100, CorrectnessPassed, 0.5, 8000)
	setTestRunToolChoice(&baseline, ToolChoiceAuto)
	setTestRunToolChoice(&candidate, ToolChoiceRequired)
	if _, err := Compare(baseline, candidate); err == nil || !strings.Contains(err.Error(), "tool_choice") {
		t.Fatalf("tool-choice mismatch error = %v", err)
	}

	candidate = comparisonRun("bench-00000000000000000000000000000013", 100, CorrectnessPassed, 0.5, 8000)
	setTestRunToolChoice(&candidate, ToolChoiceAuto)
	candidate.Requested.TokenBudget--
	if _, err := Compare(baseline, candidate); err == nil || !strings.Contains(err.Error(), "output-token reservation budgets") {
		t.Fatalf("token-budget mismatch error = %v", err)
	}
}

func setTestRunToolChoice(record *RunRecord, choice ToolChoiceMode) {
	record.Requested.ToolChoice = choice
	for i := range record.Workloads {
		if record.Workloads[i].Name != "tool_round_trip" {
			continue
		}
		for j := range record.Workloads[i].Samples {
			for k := range record.Workloads[i].Samples[j].Requests {
				record.Workloads[i].Samples[j].Requests[k].ToolChoice = choice
			}
		}
	}
}

func TestCompareRejectsDifferentEffectiveRequestTokenBudgets(t *testing.T) {
	baseline := comparisonRun("bench-00000000000000000000000000000021", 100, CorrectnessPassed, 0.5, 8000)
	candidate := comparisonRun("bench-00000000000000000000000000000022", 100, CorrectnessPassed, 0.5, 8000)
	candidate.Workloads[0].Samples[0].Requests[0].MaxTokens = 2
	candidate.OutputTokensReserved++
	if _, err := Compare(baseline, candidate); err == nil || !strings.Contains(err.Error(), "effective output-token budget differs") {
		t.Fatalf("effective budget mismatch error = %v", err)
	}
}
