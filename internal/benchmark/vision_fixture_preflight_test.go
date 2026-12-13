package benchmark

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestVisionFixtureFailureSurfacesBeforeAnyModelRequest verifies that a
// deterministic vision fixture generation failure is returned as an actionable
// wrapped error before any preflight or inference request reaches the proxy,
// rather than collapsing into an empty workload list and a generic invalid
// report downstream.
func TestVisionFixtureFailureSurfacesBeforeAnyModelRequest(t *testing.T) {
	server, state := newVisionFakeProxy(t, "unused")
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0

	original := buildVisionFixture
	buildVisionFixture = func() (VisionFixture, error) {
		return VisionFixture{}, errors.New("generated vision fixture exceeds its byte limit")
	}
	t.Cleanup(func() { buildVisionFixture = original })

	_, err = Run(context.Background(), visionRunOptions(client))
	if err == nil {
		t.Fatal("Run succeeded despite fixture generation failure")
	}
	if !strings.Contains(err.Error(), "vision fixture generation failed") ||
		!strings.Contains(err.Error(), "exceeds its byte limit") {
		t.Fatalf("Run error = %v, want wrapped actionable fixture failure", err)
	}
	if state.total.Load() != 0 {
		t.Fatalf("fixture failure reached the proxy with %d requests", state.total.Load())
	}
}

// TestVisionFixtureSuccessIsReusedAcrossTheRun verifies that the fixture built
// during the preflight is the same fixture passed to the workload runner; no
// second build occurs mid-run.
func TestVisionFixtureSuccessIsReusedAcrossTheRun(t *testing.T) {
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

	builds := 0
	original := buildVisionFixture
	buildVisionFixture = func() (VisionFixture, error) {
		builds++
		return fixture, nil
	}
	t.Cleanup(func() { buildVisionFixture = original })

	record, err := Run(context.Background(), visionRunOptions(client))
	if err != nil {
		t.Fatal(err)
	}
	if builds != 1 {
		t.Fatalf("fixture built %d times, want exactly 1", builds)
	}
	if state.chat.Load() != 1 {
		t.Fatalf("completion requests = %d, want exactly 1", state.chat.Load())
	}
	if record.Status != RunCompleted {
		t.Fatalf("run status = %q, want completed", record.Status)
	}
}

// TestVisionFixtureFailureDoesNotSilentlyEmptyWorkloads pins the core
// regression: no code path may turn fixture generation failure into an empty
// workload list with a generic downstream error.
func TestVisionFixtureFailureDoesNotSilentlyEmptyWorkloads(t *testing.T) {
	server, _ := newVisionFakeProxy(t, "unused")
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0

	original := buildVisionFixture
	buildVisionFixture = func() (VisionFixture, error) {
		return VisionFixture{}, errors.New("could not encode vision fixture")
	}
	t.Cleanup(func() { buildVisionFixture = original })

	record, err := Run(context.Background(), visionRunOptions(client))
	if err == nil {
		t.Fatalf("Run succeeded with empty fixture; record = %+v", record)
	}
	if !strings.Contains(err.Error(), "could not encode vision fixture") {
		t.Fatalf("Run error = %v, want underlying encode failure", err)
	}
	if strings.Contains(err.Error(), "invalid report") || strings.Contains(err.Error(), "benchmark produced") {
		t.Fatalf("Run error = %v, must not collapse into generic invalid report", err)
	}
}
