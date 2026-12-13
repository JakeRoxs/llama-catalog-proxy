package benchmark

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/modeldiagnostics"
)

// visionFakeProxy is a minimal deterministic stand-in for the llama-swap
// diagnostics and inference API. It counts every request and replies with a
// fixed completion string so vision-mode tests stay local and reproducible.
type visionFakeProxy struct {
	t     *testing.T
	chat  atomic.Int32
	total atomic.Int32
	reply string
}

func newVisionFakeProxy(t *testing.T, reply string) (*httptest.Server, *visionFakeProxy) {
	t.Helper()
	state := &visionFakeProxy{t: t, reply: reply}
	server := httptest.NewServer(state)
	t.Cleanup(server.Close)
	return server, state
}

func (s *visionFakeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.total.Add(1)
	if strings.HasPrefix(r.URL.Path, "/diagnostics/") && r.Header.Get("Authorization") != "Bearer test-key" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/diagnostics/v1/models":
		s.serveModels(w)
	case "/v1/chat/completions":
		s.serveChat(w)
	default:
		http.NotFound(w, r)
	}
}

func (s *visionFakeProxy) serveModels(w http.ResponseWriter) {
	snapshot := modeldiagnostics.ModelSnapshot{
		Identity: modeldiagnostics.ModelIdentity{
			PublicID: "test-model", BackendID: "default", LocalID: "test-model",
		},
		Lifecycle: &modeldiagnostics.ModelLifecycleSnapshot{
			CurrentState: "ready", Observed: true, StateAtActivity: "unknown",
			TransitionEvidence: "unsupported",
			ObservedAt:         timePointer(time.Now().UTC()),
		},
	}
	_ = json.NewEncoder(w).Encode(modelsResponse{
		Records:     []*modeldiagnostics.ModelSnapshot{&snapshot},
		GeneratedAt: time.Now().UTC(),
		Coverage:    "complete",
	})
}

func (s *visionFakeProxy) serveChat(w http.ResponseWriter) {
	id := fmt.Sprintf("%032x", s.chat.Add(1))
	w.Header().Set("X-Request-ID", id)
	response, err := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"message": map[string]string{"content": s.reply}}},
	})
	if err != nil {
		s.t.Fatal(err)
	}
	_, _ = w.Write(response)
}

// visionRunOptions returns the shared run options for an acknowledged vision
// workload run with a single repetition.
func visionRunOptions(client *APIClient) RunOptions {
	options := testRunOptions(client)
	options.WorkloadMode = WorkloadVision
	options.AllowUnknownVisionCapability = true
	options.MaxOutput = 0
	return options
}

func TestVisionModeWithoutAcknowledgementIsRejectedBeforeAnyRequest(t *testing.T) {
	server, state := newVisionFakeProxy(t, "unused")
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0

	options := visionRunOptions(client)
	options.AllowUnknownVisionCapability = false

	_, err = Run(context.Background(), options)
	if err == nil || !strings.Contains(err.Error(), "vision workload requires explicit acknowledgement") {
		t.Fatalf("Run error = %v, want unknown-capability acknowledgement rejection", err)
	}
	if state.total.Load() != 0 {
		t.Fatalf("made %d requests without capability acknowledgement", state.total.Load())
	}
}

func TestVisionModeWithAcknowledgementMakesExactlyOneCompletionRequest(t *testing.T) {
	fixture, err := BuildVisionFixture()
	if err != nil {
		t.Fatal(err)
	}
	server, state := newVisionFakeProxy(t, fixture.Expected)
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0

	record, err := Run(context.Background(), visionRunOptions(client))
	if err != nil {
		t.Fatal(err)
	}
	if state.chat.Load() != 1 {
		t.Fatalf("completion requests = %d, want exactly 1", state.chat.Load())
	}
	if record.Requested.WorkloadMode != WorkloadVision || !record.Requested.VisionUnknownAcknowledged ||
		record.Requested.MaxOutput != MaxVisionOutputTokens || record.Requested.Repetitions != 1 {
		t.Fatalf("requested configuration = %+v", record.Requested)
	}
	if len(record.Workloads) != 1 {
		t.Fatalf("workload count = %d, want 1", len(record.Workloads))
	}
	workload := record.Workloads[0]
	if workload.Name != VisionWorkloadName || workload.Category != "deterministic_vision" ||
		workload.Version != VisionWorkloadVersion {
		t.Fatalf("workload identity = %+v", workload)
	}
	fixture, err = BuildVisionFixture()
	if err != nil {
		t.Fatal(err)
	}
	media := workload.InputMedia
	if media == nil || media.Encoding != "png" || media.Width != VisionImageWidth ||
		media.Height != VisionImageHeight || media.EncodedBytes != len(fixture.PNG) {
		t.Fatalf("bounded media measurement = %+v", media)
	}
	if len(workload.Samples) != 1 || workload.Samples[0].Status != SampleCompleted ||
		workload.Samples[0].Correctness != CorrectnessPassed || workload.Samples[0].RequestCount != 1 {
		t.Fatalf("sample = %+v", workload.Samples)
	}
	request := workload.Samples[0].Requests[0]
	if request.RequestBytes <= 0 || request.RequestBytes > MaxVisionRequestBytes ||
		request.ResponseBytes > MaxVisionResponseBytes || request.MaxTokens != MaxVisionOutputTokens {
		t.Fatalf("vision request bounds = %+v", request)
	}
	if record.Validation == nil || record.Validation.ExpectedChecks != 1 ||
		record.Validation.AttemptedChecks != 1 || record.Validation.PassedChecks != 1 ||
		record.Validation.FailedChecks != 0 {
		t.Fatalf("validation summary = %+v", record.Validation)
	}
}

// TestVisionReportPersistsOnlyBoundedMediaMeasurementsAndValidatorOutcome
// proves the run report carries only the bounded input-media measurement and
// the transient validator outcome. The fake proxy replies with a private
// sentinel so any persisted response text would be detectable.
func TestVisionReportPersistsOnlyBoundedMediaMeasurementsAndValidatorOutcome(t *testing.T) {
	const privateSentinel = "VISION_PRIVATE_SENTINEL"
	fixture, err := BuildVisionFixture()
	if err != nil {
		t.Fatal(err)
	}
	server, state := newVisionFakeProxy(t, privateSentinel)
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0

	record, err := Run(context.Background(), visionRunOptions(client))
	if err != nil {
		t.Fatal(err)
	}
	if state.chat.Load() != 1 {
		t.Fatalf("completion requests = %d, want 1", state.chat.Load())
	}
	if len(record.Workloads) != 1 || len(record.Workloads[0].Samples) != 1 {
		t.Fatalf("unexpected workload/sample shape: %+v", record.Workloads)
	}
	sample := record.Workloads[0].Samples[0]
	if sample.Status != SampleCompleted || sample.Correctness != CorrectnessFailed ||
		len(sample.ValidationChecks) != 1 {
		t.Fatalf("sample = %+v", sample)
	}
	if sample.ValidationChecks[0].Kind != ValidatorExactString ||
		sample.ValidationChecks[0].Status != CorrectnessFailed {
		t.Fatalf("validator outcome = %+v", sample.ValidationChecks[0])
	}

	report, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	forbidden := []string{
		privateSentinel,
		fixture.Expected,
		"data:image/png",
		"quadrant colors",
		base64.StdEncoding.EncodeToString(fixture.PNG),
	}
	for _, fragment := range forbidden {
		if strings.Contains(string(report), fragment) {
			t.Fatalf("report persisted private vision material %q", fragment)
		}
	}
}

func TestVisionModeRejectsConflictingConstraints(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(options RunOptions) RunOptions
		wantErr string
	}{
		{
			name: "streaming",
			mutate: func(options RunOptions) RunOptions {
				options.Streaming = true
				return options
			},
			wantErr: "vision workload does not support stress acknowledgement or streaming",
		},
		{
			name: "stress acknowledgement",
			mutate: func(options RunOptions) RunOptions {
				options.AllowStressWorkload = true
				return options
			},
			wantErr: "stress-load acknowledgement is only valid in stress mode",
		},
		{
			name: "output tokens above vision cap",
			mutate: func(options RunOptions) RunOptions {
				options.MaxOutput = 64
				return options
			},
			wantErr: fmt.Sprintf("vision workload output limit must not exceed %d tokens", MaxVisionOutputTokens),
		},
		{
			name: "acknowledgement outside vision mode",
			mutate: func(options RunOptions) RunOptions {
				options.WorkloadMode = WorkloadStandard
				return options
			},
			wantErr: "unknown vision capability acknowledgement is only valid in vision mode",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server, state := newVisionFakeProxy(t, "unused")
			client, err := NewAPIClient(server.URL, "test-key")
			if err != nil {
				t.Fatal(err)
			}
			client.diagnosticInterval = 0

			_, err = Run(context.Background(), testCase.mutate(visionRunOptions(client)))
			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("Run error = %v, want %q", err, testCase.wantErr)
			}
			if state.total.Load() != 0 {
				t.Fatalf("constraint %q reached the proxy with %d requests", testCase.name, state.total.Load())
			}
		})
	}
}

// TestVisionRequestExceedsBoundedRequestSize verifies the client enforces the
// 48 KiB vision request cap before any transport I/O.
func TestVisionRequestExceedsBoundedRequestSize(t *testing.T) {
	server, state := newVisionFakeProxy(t, "unused")
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0

	messages := []chatMessage{{
		Role:    "user",
		Content: strings.Repeat("x", 50<<10),
		Images:  []imagePart{{MIMEType: "image/png", Data: []byte{1, 2, 3}}},
	}}
	config := RequestedConfiguration{WorkloadMode: WorkloadVision, VisionUnknownAcknowledged: true}
	_, errorClass := client.Complete(context.Background(), "test-model", messages, syntheticWorkload{}, config, MaxVisionOutputTokens, false)
	if errorClass != "request_failed" {
		t.Fatalf("error class = %q, want request_failed", errorClass)
	}
	if state.total.Load() != 0 {
		t.Fatalf("oversized vision request reached the proxy with %d requests", state.total.Load())
	}
}

// TestVisionResponseLimitRejectsOversizedCompletion verifies the 64 KiB vision
// response cap classifies an oversized completion as response_invalid.
func TestVisionResponseLimitRejectsOversizedCompletion(t *testing.T) {
	oversized := `{"choices":[{"message":{"content":"` + strings.Repeat("y", 70<<10) + `"}}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			_, _ = w.Write([]byte(oversized))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0

	messages := []chatMessage{{
		Role: "user", Content: "describe",
		Images: []imagePart{{MIMEType: "image/png", Data: []byte{1, 2, 3}}},
	}}
	config := RequestedConfiguration{WorkloadMode: WorkloadVision, VisionUnknownAcknowledged: true}
	_, errorClass := client.Complete(context.Background(), "test-model", messages, syntheticWorkload{}, config, MaxVisionOutputTokens, false)
	if errorClass != "response_invalid" {
		t.Fatalf("error class = %q, want response_invalid", errorClass)
	}
}
