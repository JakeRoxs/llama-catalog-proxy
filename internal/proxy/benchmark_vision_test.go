package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/benchmark"
)

// decodeVisionRequest decodes a benchmark job request body through the
// production decoder with a nil client. The decoder is pure validation and
// normalization; it never contacts the benchmark API, so no network fixture
// is required and any failure below is a pure decode-layer rejection.
func decodeVisionRequest(t *testing.T, body string) (benchmark.RunOptions, error) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, benchmarkJobsPath, strings.NewReader(body))
	req.Header.Set(contentTypeHeader, "application/json")
	return decodeBenchmarkJobRequest(req, nil)
}

// TestVisionWorkloadDecodeAcceptsValidRequest verifies the happy path: the
// decoder normalizes the workload mode to vision and pins the bounded
// repetitions and output-token defaults server-side.
func TestVisionWorkloadDecodeAcceptsValidRequest(t *testing.T) {
	options, err := decodeVisionRequest(t,
		`{"backend":"local","model":"m","workload_mode":"vision","allow_unknown_vision_capability":true}`)
	if err != nil {
		t.Fatalf("valid vision request rejected: %v", err)
	}
	if options.WorkloadMode != benchmark.WorkloadVision {
		t.Fatalf("workload mode = %q, want %q", options.WorkloadMode, benchmark.WorkloadVision)
	}
	if !options.AllowUnknownVisionCapability {
		t.Fatal("unknown-capability acknowledgement not recorded")
	}
	if options.Repetitions != 1 {
		t.Fatalf("repetitions = %d, want 1 (pinned)", options.Repetitions)
	}
	if options.MaxOutput != benchmark.MaxVisionOutputTokens {
		t.Fatalf("max output = %d, want %d (pinned)", options.MaxOutput, benchmark.MaxVisionOutputTokens)
	}
	if options.Streaming {
		t.Fatal("vision request accepted streaming")
	}
	if options.Retrieval != nil || len(options.WorkloadSkips) != 0 || options.AllowStressWorkload {
		t.Fatalf("unexpected mode spillover: %+v", options)
	}
	if options.Client != nil {
		t.Fatal("decoder populated a client it never used")
	}
	if options.Backend != "local" || options.Model != "m" {
		t.Fatalf("backend/model not echoed: %+v", options)
	}
}

// TestVisionWorkloadDecodeAcceptsBoundedOutputCap verifies that an explicit
// output cap within the vision bound is accepted and remains server-pinned
// to the maximum allowed value.
func TestVisionWorkloadDecodeAcceptsBoundedOutputCap(t *testing.T) {
	options, err := decodeVisionRequest(t,
		`{"backend":"local","model":"m","workload_mode":"vision","allow_unknown_vision_capability":true,"max_output_tokens":32}`)
	if err != nil {
		t.Fatalf("bounded output cap rejected: %v", err)
	}
	if options.MaxOutput != benchmark.MaxVisionOutputTokens {
		t.Fatalf("max output = %d, want %d", options.MaxOutput, benchmark.MaxVisionOutputTokens)
	}
}

// TestVisionWorkloadDecodeRejectsMissingAcknowledgement verifies that the
// explicit unknown-capability acknowledgement is mandatory; a vision request
// without it fails closed before any network activity.
func TestVisionWorkloadDecodeRejectsMissingAcknowledgement(t *testing.T) {
	_, err := decodeVisionRequest(t, `{"backend":"local","model":"m","workload_mode":"vision"}`)
	if err == nil || err.Error() != "vision workload requires explicit acknowledgement that capability is unknown" {
		t.Fatalf("missing acknowledgement not rejected: err=%v", err)
	}
}

// TestVisionWorkloadDecodeRejectsStreaming verifies that streaming is
// rejected in vision mode even when the capability acknowledgement is present.
func TestVisionWorkloadDecodeRejectsStreaming(t *testing.T) {
	_, err := decodeVisionRequest(t,
		`{"backend":"local","model":"m","workload_mode":"vision","allow_unknown_vision_capability":true,"streaming":true}`)
	if err == nil || err.Error() != "vision workload does not support streaming" {
		t.Fatalf("streaming not rejected: err=%v", err)
	}
}

// TestVisionWorkloadDecodeRejectsStressAcknowledgement verifies that the
// stress workload acknowledgement does not leak into vision mode.
func TestVisionWorkloadDecodeRejectsStressAcknowledgement(t *testing.T) {
	_, err := decodeVisionRequest(t,
		`{"backend":"local","model":"m","workload_mode":"vision","allow_unknown_vision_capability":true,"allow_stress_workload":true}`)
	if err == nil || err.Error() != "vision workload does not accept retrieval settings or stress acknowledgement" {
		t.Fatalf("stress acknowledgement not rejected: err=%v", err)
	}
}

// TestVisionWorkloadDecodeRejectsRetrievalSettings verifies that any
// retrieval-specific knob supplied in vision mode is rejected, including a
// bare seed with no other retrieval fields.
func TestVisionWorkloadDecodeRejectsRetrievalSettings(t *testing.T) {
	for name, body := range map[string]string{
		"seed":         `{"backend":"local","model":"m","workload_mode":"vision","allow_unknown_vision_capability":true,"seed":42}`,
		"corpus style": `{"backend":"local","model":"m","workload_mode":"vision","allow_unknown_vision_capability":true,"corpus_style":"technical"}`,
	} {
		if _, err := decodeVisionRequest(t, body); err == nil {
			t.Errorf("%s retrieval knob accepted in vision mode", name)
		}
	}
}

// TestVisionWorkloadDecodeRejectsRepetitionsOverride verifies that the vision
// repetition count is pinned server-side and cannot be overridden by the
// client. The rejection originates in the final limits validation, which is
// the last guard before the job manager starts the run.
func TestVisionWorkloadDecodeRejectsRepetitionsOverride(t *testing.T) {
	_, err := decodeVisionRequest(t,
		`{"backend":"local","model":"m","workload_mode":"vision","allow_unknown_vision_capability":true,"repetitions":2}`)
	if err == nil || err.Error() != "vision workload uses exactly one repetition and at most 32 output tokens" {
		t.Fatalf("repetitions override not rejected: err=%v", err)
	}
}

// TestVisionWorkloadDecodeRejectsOutputCapAboveBound verifies that an output
// cap above the vision bound is rejected at decode time, covering both an
// over-cap value and a below-floor value.
func TestVisionWorkloadDecodeRejectsOutputCapAboveBound(t *testing.T) {
	for name, outputCap := range map[string]int{
		"above bound": benchmark.MaxVisionOutputTokens + 1,
		"below floor": 0,
	} {
		body := fmt.Sprintf(`{"backend":"local","model":"m","workload_mode":"vision","allow_unknown_vision_capability":true,"max_output_tokens":%d}`, outputCap)
		_, err := decodeVisionRequest(t, body)
		if err == nil || err.Error() != "vision output limit must not exceed 32 tokens" {
			t.Errorf("%s cap (%d) not rejected: err=%v", name, outputCap, err)
		}
	}
}
