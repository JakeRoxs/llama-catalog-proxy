package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
)

// TestReadOnlyUIRoutesPassThroughProcessControlsUseLease verifies that the
// read-only llama-swap UI data routes pass through without touching lease
// state, exact non-GPU controls (inflight cancel, peer refresh, docs MCP)
// pass through without lease transitions, and process/routing controls
// (unload, pause, resume, active profile) forward only after a verified
// release with a competing reservation visible at the backend.
func TestReadOnlyUIRoutesPassThroughProcessControlsUseLease(t *testing.T) {
	var backendCalls, verifications atomic.Int32
	coordinator := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		verifications.Add(1)
		return confirmedCoordinatorEvidence(), nil
	})
	backend := newLlamaSwapUILeaseBackend(t, coordinator, &backendCalls)
	defer backend.Close()
	h := newHandler(t, baseConfig(backend.URL)).(*Handler)
	admit, err := newComfyUIDomainAdmission(coordinator, []string{"default"}, "default", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	h.backendAdmission = admit

	assertReadOnlyUIRoutesPassThrough(t, h, &backendCalls, &verifications, coordinator)
	assertNonGPUControlsPassThrough(t, h, &verifications, coordinator)
	beforeDenials := backendCalls.Load()
	controlCount := assertProcessControlsRequireVerifiedRelease(t, h, &verifications)
	assertDeniedRoutesFailClosed(t, h, &backendCalls, beforeDenials, controlCount)
}

// assertReadOnlyUIRoutesPassThrough drives the known read-only UI data routes
// and GET /health (served locally by the proxy, never reaching the backend),
// asserting each passes through and the lease state stays untouched.
func assertReadOnlyUIRoutesPassThrough(t *testing.T, h *Handler, backendCalls, verifications *atomic.Int32, coordinator *comfyUICoordinator) {
	t.Helper()
	// Upstream wildcards /logs/stream/{logMonitorID...} and
	// /api/models/unload/{model...} accept slash-containing IDs.
	readOnly := []string{
		"/", "/ui/", "/ui/assets/app.js", "/api/ui/session", "/api/version", "/api/profiles",
		"/favicon.ico",
		"/v1/models", "/models", "/running", "/wol-health", "/metrics",
		"/logs", "/logs/stream", "/logs/stream/model-1",
		"/logs/stream/group/monitor-1",
		"/api/events", "/api/events/logs",
		"/api/metrics/activity", "/api/metrics/stats",
		"/api/metrics/overview", "/api/metrics/diagnostics",
		"/api/performance", "/api/hardware", "/api/tailcat", "/api/peers",
		"/api/captures/capture-1",
	}
	for _, path := range readOnly {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Errorf("GET %s status=%d want=200 body=%q", path, w.Code, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if w.Code != http.StatusOK {
		t.Errorf("GET /health status=%d want=200 body=%q", w.Code, w.Body.String())
	}
	if backendCalls.Load() != int32(len(readOnly)) || verifications.Load() != 0 ||
		coordinator.snapshot().State != "unknown" {
		t.Fatalf("read-only UI touched lease state: backend=%d verify=%d state=%+v",
			backendCalls.Load(), verifications.Load(), coordinator.snapshot())
	}
}

// assertNonGPUControlsPassThrough drives the exact non-GPU controls
// (inflight cancel, peer refresh, docs MCP) and asserts they pass through
// without lease transitions.
func assertNonGPUControlsPassThrough(t *testing.T, h *Handler, verifications *atomic.Int32, coordinator *comfyUICoordinator) {
	t.Helper()
	for _, path := range []string{"/api/inflight/job-1/cancel", "/api/peers/peer-1/refresh", "/api/mcp"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		if w.Code != http.StatusOK {
			t.Errorf("POST %s status=%d want=200 body=%q", path, w.Code, w.Body.String())
		}
	}
	if verifications.Load() != 0 || coordinator.snapshot().State != "unknown" {
		t.Fatalf("non-GPU control touched lease state: verify=%d state=%+v", verifications.Load(), coordinator.snapshot())
	}
}

// assertProcessControlsRequireVerifiedRelease drives process/routing controls
// (unload, pause, resume, active profile) and the audio.cpp page path, which
// forward only with a released lease and one competing reservation visible at
// the backend (asserted in the fake). Wildcard model IDs remain lease-gated,
// never pass-through. It returns the number of forwarded controls.
func assertProcessControlsRequireVerifiedRelease(t *testing.T, h *Handler, verifications *atomic.Int32) int {
	t.Helper()
	controls := [][2]string{
		{http.MethodGet, "/unload"},
		{http.MethodPost, "/api/models/unload"},
		{http.MethodPost, "/api/models/unload/test-model"},
		{http.MethodPost, "/api/models/unload/group/test-model"},
		{http.MethodPost, "/api/models/pause"},
		{http.MethodPost, "/api/models/resume"},
		{http.MethodPut, "/api/profiles/active"},
		{http.MethodGet, "/audiocpp"},
		{http.MethodGet, "/audiocpp/"},
		{http.MethodPost, "/audiocpp/api/health"},
	}
	for _, control := range controls {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(control[0], control[1], nil))
		if w.Code != http.StatusNoContent {
			t.Fatalf("%s %s status=%d want=204 body=%q", control[0], control[1], w.Code, w.Body.String())
		}
	}
	if verifications.Load() != 1 {
		t.Fatalf("process controls did not drive exactly one verified reconciliation: verify=%d", verifications.Load())
	}
	return len(controls)
}

// assertDeniedRoutesFailClosed drives wrong methods, wrong path shapes, and
// unknown routes, asserting each fails closed with 503 without reaching the
// backend beyond the calls already counted in beforeDenials; forwardedControls
// is the count of lease-gated controls that legitimately reached the backend.
func assertDeniedRoutesFailClosed(t *testing.T, h *Handler, backendCalls *atomic.Int32, beforeDenials int32, forwardedControls int) {
	t.Helper()
	denied := [][2]string{
		{http.MethodGet, "/api/mcp"},
		{http.MethodPost, "/api/inflight/job-1"},
		{http.MethodPost, "/api/peers/peer-1/refresh/extra"},
		{http.MethodGet, "/api/models/unload/test-model"},
		{http.MethodPost, "/api/models/unload/"},
		{http.MethodPost, "/api/ui/session"},
		{http.MethodGet, "/api/ui/session/extra"},
		{http.MethodPost, "/api/metrics/overview"},
		{http.MethodPost, "/api/metrics/diagnostics"},
		{http.MethodGet, "/api/metrics/diagnostics/extra"},
		{http.MethodGet, "/api/unknown"},
		{http.MethodPost, "/api/unknown"},
	}
	for _, route := range denied {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(route[0], route[1], nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s status=%d want=503 body=%q", route[0], route[1], w.Code, w.Body.String())
		}
	}
	if backendCalls.Load() != beforeDenials+int32(forwardedControls) {
		t.Fatalf("denied route reached the backend: calls=%d", backendCalls.Load())
	}
}

// TestNonGPUControlsDoNotWaitBehindDrain verifies that in-flight cancellation,
// peer refresh, and the docs MCP endpoint are admitted while a ComfyUI lease
// is active with an outstanding submission: they never initiate GPU work, so
// they must not queue behind a release/drain they could be needed to unblock.
func TestNonGPUControlsDoNotWaitBehindDrain(t *testing.T) {
	var verifications atomic.Int32
	coordinator := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		verifications.Add(1)
		return confirmedCoordinatorEvidence(), nil
	})
	if _, err := coordinator.reconcileInitial(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	leaseID, finishSubmission, err := coordinator.admitPrompt()
	if err != nil {
		t.Fatal(err)
	}
	if err := coordinator.activate(leaseID); err != nil {
		t.Fatal(err)
	}
	admit, err := newComfyUIDomainAdmission(coordinator, []string{"default"}, "default", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	before := coordinator.snapshot()
	for _, route := range [][2]string{
		{http.MethodPost, "/api/inflight/job-1/cancel"},
		{http.MethodPost, "/api/peers/peer-1/refresh"},
		{http.MethodPost, "/api/mcp"},
	} {
		done, allowed := admit(httptest.NewRequest(route[0], route[1], nil), "default")
		if !allowed || done != nil {
			t.Fatalf("%s %s was lease-gated: allowed=%v done=%v", route[0], route[1], allowed, done != nil)
		}
	}
	after := coordinator.snapshot()
	if after != before || verifications.Load() != 1 {
		t.Fatalf("non-GPU control changed lease state: before=%+v after=%+v verify=%d", before, after, verifications.Load())
	}
	finishSubmission()
}

// TestProcessControlReleasesActiveComfyUIBeforeForwarding drives a process
// control (POST /api/models/pause) while ComfyUI holds an active lease and
// asserts forwarding happens only after the verified release and competing
// reservation.
func TestProcessControlReleasesActiveComfyUIBeforeForwarding(t *testing.T) {
	var verifications atomic.Int32
	coordinator := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		verifications.Add(1)
		return confirmedCoordinatorEvidence(), nil
	})
	if _, err := coordinator.reconcileInitial(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	leaseID, finishSubmission, err := coordinator.admitPrompt()
	if err != nil {
		t.Fatal(err)
	}
	if err := coordinator.activate(leaseID); err != nil {
		t.Fatal(err)
	}
	finishSubmission()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if state := coordinator.snapshot(); state.State != "released" || state.Competing != 1 {
			t.Errorf("control forwarded without released lease and competing reservation: %+v", state)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()
	h := newHandler(t, baseConfig(backend.URL)).(*Handler)
	admit, err := newComfyUIDomainAdmission(coordinator, []string{"default"}, "default", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	h.backendAdmission = admit

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/models/pause", nil))
	if w.Code != http.StatusNoContent || verifications.Load() != 2 {
		t.Fatalf("pause handoff: status=%d verify=%d", w.Code, verifications.Load())
	}
	if state := coordinator.snapshot(); state.State != "released" {
		t.Fatalf("post-control state=%+v", state)
	}
}

// audioCppLeaseFixture holds the coordinator, verification counter, backend,
// handler and admission callback for the audio.cpp lease-gated dispatch test.
type audioCppLeaseFixture struct {
	coordinator   *comfyUICoordinator
	verifications *atomic.Int32
	backend       *httptest.Server
	h             *Handler
	admit         func(*http.Request, string) (func(), bool)
}

// newAudioCppLeaseFixture builds a coordinator whose verifier confirms, drives
// an active ComfyUI lease through reconciliation, prompt admission, activation
// and drain, then wires the fake backend (which requires a released lease with
// one competing reservation visible) and the handler's domain admission.
func newAudioCppLeaseFixture(t *testing.T) *audioCppLeaseFixture {
	t.Helper()
	verifications := &atomic.Int32{}
	coordinator := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		verifications.Add(1)
		return confirmedCoordinatorEvidence(), nil
	})
	if _, err := coordinator.reconcileInitial(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	leaseID, finishSubmission, err := coordinator.admitPrompt()
	if err != nil {
		t.Fatal(err)
	}
	if err := coordinator.activate(leaseID); err != nil {
		t.Fatal(err)
	}
	finishSubmission()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if state := coordinator.snapshot(); state.State != "released" || state.Competing != 1 {
			t.Errorf("audio.cpp request forwarded without released lease and competing reservation: %+v", state)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	h := newHandler(t, baseConfig(backend.URL)).(*Handler)
	admit, err := newComfyUIDomainAdmission(coordinator, []string{"default"}, "default", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	h.backendAdmission = admit
	return &audioCppLeaseFixture{
		coordinator:   coordinator,
		verifications: verifications,
		backend:       backend,
		h:             h,
		admit:         admit,
	}
}

// assertAudioCppRouteForwardsAfterVerifiedRelease drives one audio.cpp route
// and asserts the 204 handoff with the expected verification count, then
// confirms the lease remains released afterwards.
func assertAudioCppRouteForwardsAfterVerifiedRelease(t *testing.T, f *audioCppLeaseFixture, method, path string, wantVerifications int32) {
	t.Helper()
	f.verifications.Store(0)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	if w.Code != http.StatusNoContent || f.verifications.Load() != wantVerifications {
		t.Fatalf("%s %s handoff: status=%d verify=%d", method, path, w.Code, f.verifications.Load())
	}
	if state := f.coordinator.snapshot(); state.State != "released" {
		t.Fatalf("post-audio.cpp state=%+v", state)
	}
}

// assertAudioCppDenialsFailClosed verifies wildcard audio.cpp paths with
// slashes remain lease-gated model dispatch and wrong methods fail closed.
func assertAudioCppDenialsFailClosed(t *testing.T, f *audioCppLeaseFixture) {
	t.Helper()
	if _, allowed := f.admit(httptest.NewRequest(http.MethodGet, "/audiocpp/deep/nested/path", nil), "default"); !allowed {
		t.Fatal("GET /audiocpp/deep/nested/path was not classified as model dispatch")
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/audiocpp/", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("PUT /audiocpp/ status=%d want=503", w.Code)
	}
}

// TestAudioCppRoutesUseLeaseGatedDispatch drives the audio.cpp page path
// (GET /audiocpp/ and POST /audiocpp/api/health) while ComfyUI holds an
// active lease and asserts forwarding happens only after the verified release
// and competing reservation: the audio.cpp routes can start the fixed
// audiocpp_auto process, so they never pass through unleased.
func TestAudioCppRoutesUseLeaseGatedDispatch(t *testing.T) {
	f := newAudioCppLeaseFixture(t)
	defer f.backend.Close()

	// The first request drives a verified release of the active lease.
	assertAudioCppRouteForwardsAfterVerifiedRelease(t, f, http.MethodGet, "/audiocpp/", 1)
	// Later requests forward on the already-released state without re-verifying.
	assertAudioCppRouteForwardsAfterVerifiedRelease(t, f, http.MethodPost, "/audiocpp/api/health", 0)
	assertAudioCppDenialsFailClosed(t, f)
}

// TestUnclassifiedManagedRoutesFailClosed covers unknown GET and POST routes
// and wrong-method/wrong-shape variants of known controls on a managed
// backend: they are denied without reaching the backend or touching lease
// state, while unmanaged backend IDs still pass through.
func TestUnclassifiedManagedRoutesFailClosed(t *testing.T) {
	var backendCalls, verifications atomic.Int32
	coordinator := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		verifications.Add(1)
		return confirmedCoordinatorEvidence(), nil
	})
	backend := newLlamaSwapUILeaseBackend(t, coordinator, &backendCalls)
	defer backend.Close()
	h := newHandler(t, baseConfig(backend.URL)).(*Handler)
	admit, err := newComfyUIDomainAdmission(coordinator, []string{"default"}, "default", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	h.backendAdmission = admit

	for _, test := range []struct{ method, path string }{
		{http.MethodGet, "/api/unknown"},
		{http.MethodPost, "/api/unknown"},
		{http.MethodGet, "/api/mcp"},
		{http.MethodPost, "/api/inflight/job-1"},
		{http.MethodPost, "/api/peers/peer-1/refresh/extra"},
		{http.MethodPost, "/api/models/pause/extra"},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(test.method, test.path, nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s status=%d want=503 body=%q", test.method, test.path, w.Code, w.Body.String())
		}
	}
	if backendCalls.Load() != 0 || verifications.Load() != 0 {
		t.Fatalf("unclassified route reached the backend or lease state: backend=%d verify=%d", backendCalls.Load(), verifications.Load())
	}
	if done, allowed := admit(httptest.NewRequest(http.MethodGet, "/api/unknown", nil), "outside-domain"); !allowed || done != nil {
		t.Fatal("unmanaged backend did not pass through an unclassified route")
	}
}

func newLlamaSwapUILeaseBackend(t *testing.T, coordinator *comfyUICoordinator, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		leaseGated := r.URL.Path == "/api/models/unload" ||
			r.URL.Path == "/api/models/pause" ||
			r.URL.Path == "/api/models/resume" ||
			r.URL.Path == "/unload" ||
			r.URL.Path == "/api/profiles/active" ||
			r.URL.Path == "/v1/chat/completions" ||
			strings.HasPrefix(r.URL.Path, "/api/models/unload/") ||
			strings.HasPrefix(r.URL.Path, "/audiocpp")
		if leaseGated {
			if state := coordinator.snapshot(); state.State != "released" || state.Competing != 1 {
				t.Errorf("lease-gated request %s %s forwarded without released lease: %+v", r.Method, r.URL.Path, state)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// Read-only data routes and non-GPU controls pass through;
		// denials are asserted via the backend call count.
		w.WriteHeader(http.StatusOK)
	}))
}

func TestComfyUIDomainFirstPromptActivation(t *testing.T) {
	for _, test := range []struct {
		name       string
		status     int
		wantState  string
		wantStatus int
	}{
		{"accepted prompt activates lease", http.StatusAccepted, "active", http.StatusAccepted},
		{"validation failure leaves lease unknown until verified reconciliation", http.StatusBadRequest, "unknown", http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			runComfyUIDomainFirstPromptActivationCase(t, test.status, test.wantState, test.wantStatus)
		})
	}
}

func TestComfyUIStartModelUsesComfyUILease(t *testing.T) {
	var verifications atomic.Int32
	coordinator := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		verifications.Add(1)
		return confirmedCoordinatorEvidence(), nil
	})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	h := newHandler(t, baseConfig(backend.URL)).(*Handler)
	admit, err := newComfyUIDomainAdmission(coordinator, []string{"default"}, "default", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	h.backendAdmission = admit

	for _, tc := range []struct {
		path, state string
		checks      int32
	}{
		{"/upstream/comfyui_auto/?_=1", "active", 0},
		{"/upstream/comfyui_auto/?_=2", "active", 0},
		{"/upstream/other/?_=3", "released", 1},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if state := coordinator.snapshot(); w.Code != http.StatusOK || state.State != tc.state || verifications.Load() != tc.checks {
			t.Fatalf("GET %s: status=%d state=%+v verifications=%d", tc.path, w.Code, state, verifications.Load())
		}
	}
}

func runComfyUIDomainFirstPromptActivationCase(t *testing.T, status int, wantState string, wantStatus int) {
	var sends atomic.Int32
	c := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		return confirmedCoordinatorEvidence(), nil
	})
	if _, err := c.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	backend := newFirstPromptActivationBackend(t, c, status, &sends)
	defer backend.Close()
	cfg := baseConfig(backend.URL)
	cfg.PathRoutes = map[string]string{"/comfyui": "default"}
	h := newHandler(t, cfg).(*Handler)
	admit, err := newComfyUIDomainAdmission(c, []string{"default"}, "default", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	h.backendAdmission = admit
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/comfyui/prompt", nil))
	assertFirstPromptResponse(t, c, w, sends.Load(), wantState, wantStatus)
	if wantState == "unknown" {
		assertFailedPromptRecoversBeforeCompetingAdmission(t, c, admit)
	}
}

func newFirstPromptActivationBackend(t *testing.T, c *comfyUICoordinator, status int, sends *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sends.Add(1)
		state := c.snapshot()
		if state.State != "acquiring" || state.Submissions != 1 || state.LeaseID == "" {
			t.Errorf("first prompt was forwarded without an acquisition reservation: %+v", state)
		}
		if status == http.StatusBadRequest {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"type":"prompt_outputs_failed_validation","message":"Prompt outputs failed validation"}}`))
			return
		}
		w.WriteHeader(status)
	}))
}

func assertFirstPromptResponse(t *testing.T, c *comfyUICoordinator, w *httptest.ResponseRecorder, sends int32, wantState string, wantStatus int) {
	t.Helper()
	if state := c.snapshot(); w.Code != wantStatus || sends != 1 || state.State != wantState || state.Submissions != 0 {
		t.Fatalf("first prompt status=%d sends=%d state=%+v", w.Code, sends, state)
	}
}

func assertFailedPromptRecoversBeforeCompetingAdmission(
	t *testing.T, c *comfyUICoordinator, admit func(*http.Request, string) (func(), bool),
) {
	t.Helper()
	done, allowed := admit(httptest.NewRequest(http.MethodGet, "/props", nil), "default")
	if !allowed || done == nil {
		t.Fatal("failed first prompt did not trigger verified release before competing admission")
	}
	if state := c.snapshot(); state.State != "released" || state.Competing != 1 {
		t.Fatalf("competing admission was not backed by confirmed release: %+v", state)
	}
	done()
}

func TestComfyUIDomainAdmissionBootstrapsWhenComfyUIIsStopped(t *testing.T) {
	var sends atomic.Int32
	c := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		return ComfyUIReleaseResult{State: "unknown"}, errComfyUIServiceUnavailable
	})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sends.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer backend.Close()
	h := newHandler(t, baseConfig(backend.URL)).(*Handler)
	admit, err := newComfyUIDomainAdmission(c, []string{"default"}, "default", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	h.backendAdmission = admit

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/props", nil))
	if state := c.snapshot(); w.Code != http.StatusAccepted || sends.Load() != 1 || state.State != "released" {
		t.Fatalf("stopped-service bootstrap status=%d sends=%d state=%+v", w.Code, sends.Load(), state)
	}
	if receipt := c.receipt; receipt.State != "stopped" || receipt.FreeRequested {
		t.Fatalf("stopped-service bootstrap claimed a free operation: %+v", receipt)
	}
}

// runCompetingStartRetry drives the two-attempt model-start retry against the
// given coordinator and asserts the lease hand-off: the first attempt is
// rejected with service-unavailable, the second is accepted, exactly one start
// is forwarded, and the coordinator is released after two verifications.
func runCompetingStartRetry(t *testing.T, coordinator *comfyUICoordinator, verifications *atomic.Int32) {
	starts := atomic.Int32{}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		starts.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer backend.Close()

	h := newHandler(t, baseConfig(backend.URL)).(*Handler)
	admit, err := newComfyUIDomainAdmission(coordinator, []string{"default"}, "default", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	h.backendAdmission = admit

	for i, wantStatus := range []int{http.StatusServiceUnavailable, http.StatusAccepted} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/upstream/other/?_=retry", nil))
		if w.Code != wantStatus {
			t.Fatalf("start attempt %d status=%d want=%d body=%q", i+1, w.Code, wantStatus, w.Body.String())
		}
	}
	if starts.Load() != 1 || verifications.Load() != 2 || coordinator.snapshot().State != "released" {
		t.Fatalf("starts=%d verifications=%d state=%+v", starts.Load(), verifications.Load(), coordinator.snapshot())
	}
}

func TestCompetingStartRetriesAfterTransientInitialReconciliationFailure(t *testing.T) {
	var verifications atomic.Int32
	coordinator := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		if verifications.Add(1) == 1 {
			return ComfyUIReleaseResult{State: "unknown"}, errors.New("temporary queue probe failure")
		}
		return confirmedCoordinatorEvidence(), nil
	})
	runCompetingStartRetry(t, coordinator, &verifications)
}

func TestCompetingStartRetriesAfterAmbiguousReconciliationFailure(t *testing.T) {
	var verifications atomic.Int32
	coordinator := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		if verifications.Add(1) == 1 {
			return ComfyUIReleaseResult{State: "unknown", FreeRequested: true}, ErrComfyUIReleaseUnknown
		}
		return confirmedCoordinatorEvidence(), nil
	})
	runCompetingStartRetry(t, coordinator, &verifications)
}

func TestFirstComfyUIRunLetsSchedulerSwapBeforeCheckingVRAM(t *testing.T) {
	var verifies, sends atomic.Int32
	for _, endpoint := range []string{"/comfyui/prompt", "/comfyui/api/prompt"} {
		t.Run(endpoint, func(t *testing.T) {
			verifies.Store(0)
			sends.Store(0)
			c := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
				verifies.Add(1)
				return ComfyUIReleaseResult{FreeRequested: true}, ErrComfyUIReleaseUnknown
			})
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				sends.Add(1)
				if req.Method != http.MethodPost || req.URL.Path != endpoint || c.snapshot().State != "acquiring" {
					t.Errorf("unexpected scheduler request %s %s, lease state=%+v", req.Method, req.URL.Path, c.snapshot())
				}
				w.WriteHeader(http.StatusAccepted)
			}))
			defer backend.Close()
			cfg := baseConfig(backend.URL)
			cfg.PathRoutes = map[string]string{"/comfyui": "default"}
			h := newHandler(t, cfg).(*Handler)
			admit, err := newComfyUIDomainAdmission(c, []string{"default"}, "default", time.Second)
			if err != nil {
				t.Fatal(err)
			}
			h.backendAdmission = admit
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, endpoint, nil))
			if w.Code != http.StatusAccepted || sends.Load() != 1 || verifies.Load() != 0 || c.snapshot().State != "active" {
				t.Fatalf("status=%d sends=%d checks=%d state=%+v", w.Code, sends.Load(), verifies.Load(), c.snapshot())
			}
		})
	}
}

func TestComfyUIRunDoesNotBypassUnknownRelease(t *testing.T) {
	c := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		return ComfyUIReleaseResult{FreeRequested: true}, ErrComfyUIReleaseUnknown
	})
	admit, err := newComfyUIDomainAdmission(c, []string{"default"}, "default", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, allowed := admit(httptest.NewRequest(http.MethodGet, "/props", nil), "default"); allowed {
		t.Fatal("ambiguous release admitted a competing request")
	}
	if _, allowed := admit(httptest.NewRequest(http.MethodPost, "/comfyui/api/prompt", nil), "default"); allowed {
		t.Fatal("ambiguous release admitted a prompt")
	}
	if _, allowed := admit(httptest.NewRequest(http.MethodGet, "/upstream/comfyui_auto/?_=1", nil), "default"); allowed {
		t.Fatal("ambiguous release admitted an explicit start")
	}
}

func TestComfyUIRunCanAcquireAfterPreFreeProbeFailure(t *testing.T) {
	checks := 0
	c := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		checks++
		return ComfyUIReleaseResult{}, ErrComfyUIReleaseUnknown
	})
	admit, err := newComfyUIDomainAdmission(c, []string{"default"}, "default", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, allowed := admit(httptest.NewRequest(http.MethodGet, "/props", nil), "default"); allowed {
		t.Fatal("failed probe admitted a competing request")
	}
	done, allowed := admit(httptest.NewRequest(http.MethodPost, "/comfyui/api/prompt", nil), "default")
	if !allowed || done == nil || checks != 1 || c.snapshot().State != "acquiring" {
		t.Fatalf("allowed=%v checks=%d state=%+v", allowed, checks, c.snapshot())
	}
	done()
	if _, allowed := admit(httptest.NewRequest(http.MethodPost, "/comfyui/api/prompt", nil), "default"); allowed {
		t.Fatal("scheduler dispatch without activation reopened admission")
	}
}

func TestLlamaSwapModelStartRecoversWhenActiveComfyUIIsStopped(t *testing.T) {
	var verifications, schedulerCalls atomic.Int32
	c := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		if verifications.Add(1) == 1 {
			return confirmedCoordinatorEvidence(), nil
		}
		return ComfyUIReleaseResult{State: "unknown"}, errComfyUIServiceUnavailable
	})
	if _, err := c.reconcileInitial(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	leaseID, finishPrompt, err := c.admitPrompt()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.activate(leaseID); err != nil {
		t.Fatal(err)
	}
	finishPrompt()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		schedulerCalls.Add(1)
		if state := c.snapshot(); state.State != "released" || state.Competing != 1 {
			t.Errorf("model start reached scheduler without a stopped ComfyUI handoff: %+v", state)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer backend.Close()
	h := newHandler(t, baseConfig(backend.URL)).(*Handler)
	admit, err := newComfyUIDomainAdmission(c, []string{"default"}, "default", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	h.backendAdmission = admit
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/upstream/GLM-4.7-Flash-30B-A3B/", nil))
	if w.Code != http.StatusAccepted || schedulerCalls.Load() != 1 || verifications.Load() != 2 || c.snapshot().State != "released" {
		t.Fatalf("model start recovery: status=%d scheduler=%d verifications=%d state=%+v", w.Code, schedulerCalls.Load(), verifications.Load(), c.snapshot())
	}
}

func TestComfyUIRootBootstrapsThroughSchedulerWhenPersistentServiceIsStopped(t *testing.T) {
	var schedulerCalls atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		schedulerCalls.Add(1)
		if req.Method != http.MethodGet || req.URL.Path != "/comfyui/" {
			t.Errorf("unexpected scheduler request: %s %s", req.Method, req.URL.Path)
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("comfy-ui"))
	}))
	defer backend.Close()

	cfg := baseConfig(backend.URL)
	cfg.PathRoutes = map[string]string{"/comfyui": "default"}
	cfg.Peer = &config.PeerConfig{
		NodeID: "owner", Listen: "127.0.0.1:9294", TLSCertFile: "cert.pem", TLSKeyFile: "key.pem",
		ComfyUIResultRead: &config.ComfyUIResultReadConfig{URL: "http://127.0.0.1:1"},
		ComfyUILease: &config.ComfyUILeaseConfig{
			ReleaseTimeout: "5s", PollInterval: "100ms", QueueIdleSamples: 2,
			MinimumFreeVRAMBytes: map[string]int64{"cuda:0": 1},
			AdmissionBackends:    []string{"default"},
		},
	}
	h := newHandler(t, cfg).(*Handler)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/comfyui/", nil))
	if w.Code != http.StatusOK || w.Body.String() != "comfy-ui" || schedulerCalls.Load() != 1 {
		t.Fatalf("ComfyUI root bootstrap: status=%d body=%q scheduler=%d", w.Code, w.Body.String(), schedulerCalls.Load())
	}
}

// handoffFixture holds the shared scenario state for the admission handoff
// test so the top-level test stays a simple true/false subtest loop.
type handoffFixture struct {
	ctx     context.Context
	cancel  context.CancelFunc
	checks  atomic.Int32
	sends   atomic.Int32
	started chan struct{}
	unblock chan struct{}
	c       *comfyUICoordinator
	backend *httptest.Server
	h       *Handler
	admit   func(*http.Request, string) (func(), bool)
	status  func(method, path string) int
	result  chan int
	id      string
}

// newHandoffFixture builds the coordinator, backend, handler and admission
// used by the handoff scenario. The verifier confirms on its first call and
// then blocks on the fixture's unblock channel until the test releases it.
func newHandoffFixture(t *testing.T, verifyOK bool) *handoffFixture {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	f := &handoffFixture{
		ctx:     ctx,
		cancel:  cancel,
		started: make(chan struct{}),
		unblock: make(chan struct{}),
	}
	f.c = newComfyUICoordinator(func(ctx context.Context) (ComfyUIReleaseResult, error) {
		call := f.checks.Add(1)
		if call == 1 {
			return confirmedCoordinatorEvidence(), nil
		}
		if call > 2 {
			if !verifyOK {
				return ComfyUIReleaseResult{FreeRequested: true}, ErrComfyUIReleaseUnknown
			}
			return confirmedCoordinatorEvidence(), nil
		}
		close(f.started)
		select {
		case <-ctx.Done():
			return ComfyUIReleaseResult{}, ctx.Err()
		case <-f.unblock:
		}
		if !verifyOK {
			return ComfyUIReleaseResult{}, ErrComfyUIReleaseUnknown
		}
		return confirmedCoordinatorEvidence(), nil
	})
	f.backend = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.sends.Add(1)
		if state := f.c.snapshot(); state.State != "released" || state.Competing != 1 {
			t.Errorf("backend called without a competing reservation: %+v", state)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	f.h = newHandler(t, baseConfig(f.backend.URL)).(*Handler)
	admit, err := newComfyUIDomainAdmission(f.c, []string{"default", "alternate"}, "default", 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	f.h.backendAdmission = admit
	f.admit = admit
	f.status = func(method, path string) int {
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, method, path, nil))
		return w.Code
	}
	return f
}

// exercisePreconditions validates the unmanaged backend, unknown startup state,
// reconciliation, lease-gated dispatch routes and the noncanonical path.
func exercisePreconditions(t *testing.T, f *handoffFixture) {
	if done, allowed := f.admit(httptest.NewRequest(http.MethodGet, "/props", nil), "outside-domain"); !allowed || done != nil {
		t.Fatal("unmanaged backend was gated")
	}
	if f.c.snapshot().State != "unknown" || f.checks.Load() != 0 {
		t.Fatalf("coordinator did not start unknown: state=%+v checks=%d", f.c.snapshot(), f.checks.Load())
	}
	if _, err := f.c.reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/upstream/example/", "/v1/realtime"} {
		if got := f.status(http.MethodGet, path); got != http.StatusAccepted {
			t.Fatalf("model dispatch route %s did not use lease handoff: status=%d", path, got)
		}
	}
	if got := f.status(http.MethodGet, "/%70rops"); got != http.StatusServiceUnavailable {
		t.Fatalf("noncanonical model path was admitted: status=%d", got)
	}
	if f.sends.Load() != 2 {
		t.Fatalf("recognized model dispatch routes were not forwarded: %d", f.sends.Load())
	}
}

// reserveAndDrain reserves the first prompt, activates the lease, drains the
// submission, and blocks until release verification has started.
func reserveAndDrain(t *testing.T, f *handoffFixture) {
	prompt := httptest.NewRequestWithContext(f.ctx, http.MethodPost, "/comfyui/api/prompt", nil)
	if _, allowed := f.admit(prompt, "alternate"); allowed {
		t.Fatal("managed non-prompt backend admitted a prompt")
	}
	finish, allowed := f.admit(prompt, "default")
	if !allowed || finish == nil {
		t.Fatal("prompt could not reserve during acquisition")
	}
	f.id = f.c.snapshot().LeaseID // Test observation only, not a helper credential exchange.
	if _, allowed := f.admit(prompt, "default"); allowed {
		t.Fatal("second prompt was admitted before helper activation")
	}
	if err := f.c.activate(f.id); err != nil {
		t.Fatal(err)
	}
	f.result = make(chan int, 1)
	go func() { f.result <- f.status(http.MethodGet, "/props?model=example") }()
	waitCoordinatorState(t, f.c, "draining")
	if f.sends.Load() != 2 || f.checks.Load() != 1 {
		t.Fatal("forwarding or verification started before the prompt drained")
	}
	if _, allowed := f.admit(prompt, "default"); allowed {
		t.Fatal("draining admitted a new prompt")
	}
	finish()
	select {
	case <-f.started:
	case <-f.ctx.Done():
		t.Fatal("release verification did not start")
	}
	if f.sends.Load() != 2 {
		t.Fatal("competing GET reached the backend before verification")
	}
	close(f.unblock)
}

// unblockAndVerify releases the unblock channel, validates the handoff result,
// and exercises the confirmed stop-receipt reuse or the blocked rejection path.
func unblockAndVerify(t *testing.T, f *handoffFixture, verifyOK bool) {
	wantStatus, wantSends := http.StatusServiceUnavailable, int32(2)
	if verifyOK {
		wantStatus, wantSends = http.StatusAccepted, 3
	}
	if got := <-f.result; got != wantStatus || f.sends.Load() != wantSends || f.c.snapshot().Competing != 0 {
		t.Fatalf("handoff status=%d sends=%d state=%+v", got, f.sends.Load(), f.c.snapshot())
	}
	if verifyOK {
		if _, err := f.c.release(f.ctx, f.id); err != nil || f.checks.Load() != 2 {
			t.Fatalf("stop callback did not reuse release receipt: checks=%d err=%v", f.checks.Load(), err)
		}
	} else if _, err := f.c.reserveCompeting(); !errors.Is(err, errComfyUIAdmissionBlocked) {
		t.Fatal("unconfirmed release opened admission")
	} else if got := f.status(http.MethodPost, "/v1/chat/completions"); got != http.StatusServiceUnavailable || f.checks.Load() != 3 || f.sends.Load() != 2 {
		t.Fatal("competing POST retried an unconfirmed release or forwarded")
	}
}

func TestComfyUIDomainAdmissionHandoff(t *testing.T) {
	for _, verifyOK := range []bool{true, false} {
		name := "confirmed"
		if !verifyOK {
			name = "unknown"
		}
		t.Run(name, func(t *testing.T) {
			f := newHandoffFixture(t, verifyOK)
			defer f.backend.Close()
			defer f.cancel()
			exercisePreconditions(t, f)
			reserveAndDrain(t, f)
			unblockAndVerify(t, f, verifyOK)
		})
	}
}
