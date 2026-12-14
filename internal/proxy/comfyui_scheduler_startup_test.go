package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
)

func TestSchedulerStartupRecoveryAdmitsResidentModelWithoutFree(t *testing.T) {
	for _, singleBackend := range []bool{true, false} {
		t.Run(fmt.Sprintf("single_backend=%t", singleBackend), func(t *testing.T) {
			testSchedulerStartupAndHandoff(t, singleBackend)
		})
	}
}

func testSchedulerStartupAndHandoff(t *testing.T, singleBackend bool) {
	t.Helper()
	var freeRequests, statsRequests, runningRequests atomic.Int32
	comfy := newComfyTestServer(t, &freeRequests, &statsRequests)
	defer comfy.Close()
	backend := newComfyURunningTestServer(t, `{"running":[{"model":"resident","state":"ready"}]}`, func() {
		runningRequests.Add(1)
	})
	defer backend.Close()

	cfg := comfyUIAdmissionConfig(backend.URL, comfy.URL)
	if !singleBackend {
		cfg.Backends["other"] = config.Backend{URL: backend.URL, Prefix: "other/"}
		cfg.Peer.ComfyUILease.AdmissionBackends = append(cfg.Peer.ComfyUILease.AdmissionBackends, "other")
	}
	h := newHandler(t, cfg)
	request := func(path, body string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusAccepted {
			t.Fatalf("%s: status=%d, body=%s", path, w.Code, w.Body.String())
		}
	}
	request("/v1/chat/completions", `{"model":"resident"}`)
	wantRunning, wantFrees := int32(2), int32(0)
	if !singleBackend {
		wantRunning, wantFrees = 0, 1
	}
	if runningRequests.Load() != wantRunning || freeRequests.Load() != wantFrees || (statsRequests.Load() == 0) != singleBackend {
		t.Fatalf("startup /running=%d /free=%d /system_stats=%d", runningRequests.Load(), freeRequests.Load(), statsRequests.Load())
	}
	request("/comfyui/api/prompt", `{}`)
	request("/v1/chat/completions", `{"model":"resident"}`)
	if runningRequests.Load() != wantRunning || freeRequests.Load() != wantFrees+1 || statsRequests.Load() < 3 {
		t.Fatalf("handoff /running=%d /free=%d /system_stats=%d", runningRequests.Load(), freeRequests.Load(), statsRequests.Load())
	}
}

// newComfyURunningTestServer returns a test server that responds to /running
// with the given JSON body and to every other path with 202 Accepted. An
// optional onRunning callback is invoked on each /running request, preserving
// per-test counters that the inline handler previously updated directly.
func newComfyURunningTestServer(t *testing.T, body string, onRunning func()) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/running" {
			onRunning()
			_, _ = io.WriteString(w, body)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
}

func TestSchedulerStartupProbeRejectsInconclusiveEvidence(t *testing.T) {
	const ready = `{"running":[{"model":"resident","state":"ready"}]}`
	tests := []struct {
		name, first, second, queue string
	}{
		{"ComfyUI running", `{"running":[{"model":"comfyui_auto","state":"ready"}]}`, ready, ""},
		{"scheduler transitioning", `{"running":[{"model":"resident","state":"starting"}]}`, ready, ""},
		{"multiple processes", `{"running":[{"model":"resident","state":"ready"},{"model":"other","state":"ready"}]}`, ready, ""},
		{"unsupported response", `{"running":null}`, ready, ""},
		{"resident changed", ready, `{"running":[{"model":"other","state":"ready"}]}`, ""},
		{"busy queue", ready, ready, `[[]]`},
		{"unsupported queue", ready, ready, `null`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newComfyUIProbeTestServer(t, tc.first, tc.second, tc.queue)
			defer srv.Close()
			assertProbeStartupRejected(t, srv)
		})
	}
}

// newComfyUIProbeTestServer returns a test server that responds to /running with
// first on the first call and second on subsequent calls, and to /queue with the
// given queue body. Any other path is logged as an unexpected probe.
func newComfyUIProbeTestServer(t *testing.T, first, second, queue string) *httptest.Server {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/running":
			if calls.Add(1) == 1 {
				_, _ = io.WriteString(w, first)
			} else {
				_, _ = io.WriteString(w, second)
			}
		case "/queue":
			q := queue
			if q == "" {
				q = "[]"
			}
			_, _ = fmt.Fprintf(w, `{"queue_running":%s,"queue_pending":[]}`, q)
		default:
			t.Errorf("unexpected probe: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	return srv
}

// assertProbeStartupRejected creates a scheduler startup probe against the given
// test server and asserts that it rejects inconclusive evidence.
func assertProbeStartupRejected(t *testing.T, srv *httptest.Server) {
	t.Helper()
	probe, err := newComfyUISchedulerProbe(config.Backend{URL: srv.URL}, srv.URL, nil,
		&config.ComfyUILeaseConfig{PollInterval: "100ms"}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if probe.residentReady(t.Context(), "") {
		t.Fatal("inconclusive startup evidence accepted")
	}
}

func TestSchedulerStartupRecoveryCannotBypassAmbiguousRelease(t *testing.T) {
	var releases, probes int
	c := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		releases++
		return ComfyUIReleaseResult{FreeRequested: releases == 1}, ErrComfyUIReleaseUnknown
	})
	c.startupReady = func(context.Context) bool {
		probes++
		return probes > 1
	}
	for range 3 {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if ensureComfyUIAdmissionState(c, req, time.Second, true) {
			t.Fatal("ambiguous release admitted via startup shortcut")
		}
	}
	if probes != 1 || releases != 3 {
		t.Fatalf("scheduler probes=%d release checks=%d", probes, releases)
	}
}

func TestUnknownAdmissionRecoversOnlyResidentCompletion(t *testing.T) {
	const alias = "chat-model:preset"
	var ready, busy atomic.Bool
	probe := newResidentRecoveryProbe(t, alias, &ready, &busy)
	var releaseChecks int
	c := newComfyUICoordinator(func(context.Context) (ComfyUIReleaseResult, error) {
		releaseChecks++
		return ComfyUIReleaseResult{FreeRequested: true, FreeHTTPStatus: 200}, ErrComfyUIReleaseUnknown
	})
	c.startupReady = func(ctx context.Context) bool { return probe(ctx, "") }
	c.residentReady = probe
	admit, err := newComfyUIDomainAdmission(c, []string{"backend"}, "backend", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	request := func(path, body string) (func(), bool) {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://example.test"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		return admit(r, "backend")
	}
	const chat = "/v1/chat/completions"
	if _, ok := request(chat, `{"model":"chat-model"}`); ok || releaseChecks != 1 {
		t.Fatalf("failed initial release admitted; release checks=%d", releaseChecks)
	}
	ready.Store(true)
	finish, ok := request(chat, `{"model":"`+alias+`"}`)
	if !ok || releaseChecks != 1 {
		t.Fatalf("resident alias failed recovery; release checks=%d", releaseChecks)
	}
	if state := c.snapshot(); state.State != "unknown" || state.Competing != 1 {
		t.Fatalf("resident reservation incorrectly opened general admission: %+v", state)
	}
	if _, ok := request("/comfyui/api/prompt", `{}`); ok {
		t.Fatal("ComfyUI handoff admitted during resident recovery")
	}
	finishSecond, ok := request(chat, `{"model":"chat-model"}`)
	if !ok || releaseChecks != 1 {
		t.Fatalf("resident completion could not join an existing reservation; release checks=%d", releaseChecks)
	}
	finishSecond()
	finish()
	assertResidentRecoveryBlocksOtherRequests(t, request, &busy)
}

func newResidentRecoveryProbe(t *testing.T, alias string, ready, busy *atomic.Bool) func(context.Context, string) bool {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/running":
			body := `{"running":[]}`
			if ready.Load() {
				body = `{"running":[{"model":"chat-model","state":"ready"}]}`
			}
			_, _ = io.WriteString(w, body)
		case "/queue":
			running := "[]"
			if busy.Load() {
				running = "[[]]"
			}
			_, _ = fmt.Fprintf(w, `{"queue_running":%s,"queue_pending":[]}`, running)
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"chat-model","meta":{"llamaswap":{"type":"model","aliases":["`+alias+`"]}}},{"id":"other","meta":{"llamaswap":{"type":"model"}}}]}`)
		default:
			t.Errorf("unexpected probe: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	probe, err := newComfyUISchedulerProbe(config.Backend{URL: srv.URL}, srv.URL, nil,
		&config.ComfyUILeaseConfig{PollInterval: "100ms"}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return probe.residentReady
}

func assertResidentRecoveryBlocksOtherRequests(t *testing.T, request func(string, string) (func(), bool), busy *atomic.Bool) {
	t.Helper()
	const chat = "/v1/chat/completions"
	for _, tc := range []struct{ path, body string }{
		{chat, `{"model":"other"}`},
		{chat, `{"model":"other","model":"chat-model"}`},
		{chat + "?model=other", `{"model":"chat-model"}`},
		{"/v1/responses", `{"model":"chat-model"}`},
	} {
		if _, ok := request(tc.path, tc.body); ok {
			t.Fatalf("unexpected recovery for %s %s", tc.path, tc.body)
		}
	}
	busy.Store(true)
	if _, ok := request(chat, `{"model":"chat-model"}`); ok {
		t.Fatal("resident completion admitted with a busy ComfyUI queue")
	}
}

type schedulerHandoffCase struct {
	name, method, path, queue, snapshot string
	stopped                             bool
	want                                int
}

func TestComfyUIRecoversSchedulerHandoffAfterFailedStart(t *testing.T) {
	const ready = `{"running":[{"model":"chat-model","state":"ready"}]}`
	const idle = `{"queue_running":[],"queue_pending":[]}`
	const prompt = "/comfyui/api/prompt"
	for _, tc := range []schedulerHandoffCase{
		{"idle queue", http.MethodPost, prompt, idle, ready, false, http.StatusOK},
		{"stopped queue", http.MethodPost, prompt, "", ready, true, http.StatusOK},
		{"cold frontend", http.MethodGet, "/comfyui/", "", ready, true, http.StatusOK},
		{"explicit scheduler start", http.MethodGet, "/upstream/comfyui_auto/", "", ready, true, http.StatusOK},
		{"empty scheduler", http.MethodPost, prompt, idle, `{"running":[]}`, false, http.StatusOK},
		{"busy queue", http.MethodPost, prompt, `{"queue_running":[[]],"queue_pending":[]}`, ready, false, http.StatusServiceUnavailable},
		{"invalid queue", http.MethodPost, prompt, `{}`, ready, false, http.StatusServiceUnavailable},
		{"transitional scheduler", http.MethodPost, prompt, idle, `{"running":[{"model":"chat-model","state":"starting"}]}`, false, http.StatusServiceUnavailable},
		{"ready ComfyUI with unreachable queue", http.MethodPost, prompt, "", `{"running":[{"model":"comfyui_auto","state":"ready"}]}`, true, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) { testSchedulerHandoffRetry(t, tc) })
	}
}

func testSchedulerHandoffRetry(t *testing.T, tc schedulerHandoffCase) {
	t.Helper()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/queue" {
			t.Errorf("unexpected ComfyUI call during swap: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, tc.queue)
	}))
	t.Cleanup(origin.Close)
	if tc.stopped {
		origin.Close()
	}
	var sends atomic.Int32
	scheduler := newHandoffRetryScheduler(t, tc, &sends)
	h := newHandler(t, comfyUIAdmissionConfig(scheduler.URL, origin.URL)).(*Handler)

	first := httptest.NewRecorder()
	h.ServeHTTP(first, httptest.NewRequest(http.MethodPost, "/comfyui/api/prompt", strings.NewReader(`{}`)))
	if state := h.backendAdmissionStatus(); first.Code != http.StatusBadGateway || state.State != "unknown" || state.LeaseID != "" {
		t.Fatalf("first scheduler attempt: HTTP %d, state=%+v", first.Code, state)
	}
	next := httptest.NewRecorder()
	h.ServeHTTP(next, httptest.NewRequest(tc.method, tc.path, nil))
	if next.Code != tc.want {
		t.Fatalf("retry: HTTP %d, want %d (body %s)", next.Code, tc.want, next.Body.String())
	}
	wantSends, wantState := int32(1), "unknown"
	if tc.want == http.StatusOK {
		wantSends, wantState = 2, "active"
	}
	if state := h.backendAdmissionStatus(); state.State != wantState || sends.Load() != wantSends {
		t.Fatalf("retry: scheduler sends=%d, state=%+v; want sends=%d state=%s", sends.Load(), state, wantSends, wantState)
	}
}

func newHandoffRetryScheduler(t *testing.T, tc schedulerHandoffCase, sends *atomic.Int32) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/running" {
			_, _ = io.WriteString(w, tc.snapshot)
			return
		}
		if sends.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.Method != tc.method || r.URL.Path != tc.path {
			t.Errorf("wrong request reached scheduler: %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server
}
