package proxy

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

type comfyUILeaseActivationContextKey struct{}

type comfyUILeaseActivation struct {
	coordinator *comfyUICoordinator
	leaseID     string
}

// newComfyUIDomainAdmission coordinates ComfyUI requests, known model-dispatch
// routes, and llama-swap UI routes. On a managed backend, unclassified requests
// are rejected unless they match one of three explicit allowlists: read-only
// llama-swap UI data routes (pass-through), exact non-GPU controls such as
// in-flight cancellation and peer refresh (pass-through, never lease-gated), or
// process/routing controls (unload, pause, resume, profile activation) classified
// as competing work that forwards only after a verified ComfyUI release and an
// atomic competing reservation. This is a supported llama-swap UI subset, not
// arbitrary route coverage.
func newComfyUIDomainAdmission(coordinator *comfyUICoordinator, backendIDs []string, promptBackend string, releaseTimeout time.Duration) (func(*http.Request, string) (func(), bool), error) {
	managed, err := managedComfyUIBackends(backendIDs)
	if err != nil {
		return nil, err
	}
	if coordinator == nil || !managed[promptBackend] || releaseTimeout <= 0 || releaseTimeout > 30*time.Minute {
		return nil, errors.New("invalid ComfyUI admission domain")
	}
	return func(req *http.Request, backendID string) (func(), bool) {
		return admitComfyUIDomainRequest(coordinator, managed, promptBackend, releaseTimeout, req, backendID)
	}, nil
}

func managedComfyUIBackends(backendIDs []string) (map[string]bool, error) {
	managed := make(map[string]bool, len(backendIDs))
	for _, id := range backendIDs {
		if id == "" || managed[id] {
			return nil, errors.New("invalid managed backend IDs")
		}
		managed[id] = true
	}
	return managed, nil
}

func admitComfyUIDomainRequest(
	coordinator *comfyUICoordinator,
	managed map[string]bool,
	promptBackend string,
	releaseTimeout time.Duration,
	req *http.Request,
	backendID string,
) (func(), bool) {
	if !managed[backendID] {
		return nil, true
	}
	if req == nil || req.URL == nil || req.URL.RawPath != "" || req.Context().Err() != nil {
		return nil, false
	}
	prompt := isComfyPromptRequest(req)
	comfyUIRequest, modelRequest := isComfyUIDomainRoute(req)
	if !comfyUIRequest && !modelRequest {
		// Fail closed: unclassified managed-backend traffic is not forwarded.
		// Only the verified read-only UI/status allowlist and the exact
		// non-GPU controls (cancellation, peer refresh, docs MCP) may pass
		// through without lease transitions.
		return nil, isLlamaSwapNonGPUControlRoute(req) || isLlamaSwapReadOnlyRoute(req)
	}
	if !validComfyUIBackend(comfyUIRequest, prompt, req, backendID, promptBackend) {
		return nil, false
	}
	if prompt || isComfyUISchedulerStart(req) {
		return admitComfyUISchedulerPrompt(coordinator, req, true, releaseTimeout)
	}
	if isBodylessComfyUIFrontendRoot(req) && coordinator.needsSchedulerHandoffRetry() {
		return admitComfyUISchedulerPrompt(coordinator, req, false, releaseTimeout)
	}
	if release, allowed := tryResidentCompletion(coordinator, req, releaseTimeout, !comfyUIRequest && backendID == promptBackend); allowed {
		return release, true
	}
	if !ensureComfyUIAdmissionState(coordinator, req, releaseTimeout, !comfyUIRequest) {
		return nil, false
	}
	if comfyUIRequest {
		return admitComfyUISchedulerPrompt(coordinator, req, false, 0)
	}
	return admitCompetingModelRequest(coordinator, req, releaseTimeout)
}

func tryResidentCompletion(coordinator *comfyUICoordinator, req *http.Request, timeout time.Duration, eligibleBackend bool) (func(), bool) {
	if !eligibleBackend || coordinator.snapshot().State != "unknown" {
		return nil, false
	}
	model := residentCompletionSelector(req)
	if model == "" {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	defer cancel()
	return coordinator.reserveResidentCompletion(ctx, model)
}

// Only a normal chat completion with an unambiguous model selector qualifies.
// Use the buffered request copy so the upstream payload is never consumed.
func residentCompletionSelector(req *http.Request) string {
	const maxResidentCompletionBody = 64 << 20
	if req.Method != http.MethodPost || req.URL.Path != "/v1/chat/completions" ||
		req.URL.RawQuery != "" || req.URL.ForceQuery || req.GetBody == nil ||
		req.Header.Get("Content-Encoding") != "" || req.ContentLength > maxResidentCompletionBody {
		return ""
	}
	if mediaType, _, err := mime.ParseMediaType(req.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
		return ""
	}
	reader, err := req.GetBody()
	if err != nil || reader == nil {
		return ""
	}
	defer reader.Close()
	body, err := io.ReadAll(io.LimitReader(reader, maxResidentCompletionBody+1))
	if err != nil || len(body) > maxResidentCompletionBody {
		return ""
	}
	model, object, ambiguous, err := jsonPeerModel(body, func(string) bool { return true })
	if err != nil || ambiguous || object["model"] != model || strings.TrimSpace(model) != model {
		return ""
	}
	return model
}

func isComfyUIDomainRoute(req *http.Request) (bool, bool) {
	// The llama-swap UI starts comfyui_auto through the generic model route.
	comfyUIRequest := isComfyUISchedulerStart(req) || isComfyUIPathRequest(req)
	return comfyUIRequest, isLlamaSwapModelRequest(req) || isLlamaSwapProcessControlRoute(req) ||
		isAudioCppModelRoute(req)
}

func isBodylessComfyUIFrontendRoot(req *http.Request) bool {
	return isComfyUIFrontendRoot(req) && req.ContentLength <= 0 &&
		(req.Body == nil || req.Body == http.NoBody) && len(req.TransferEncoding) == 0
}

func isComfyUISchedulerStart(req *http.Request) bool {
	return req.Method == http.MethodGet && req.URL.Path == "/upstream/"+comfyUISchedulerModel+"/"
}

func validComfyUIBackend(comfyUIRequest, prompt bool, req *http.Request, backendID, promptBackend string) bool {
	if !comfyUIRequest {
		return true
	}
	return backendID == promptBackend && (!prompt || (req.URL.RawQuery == "" && !req.URL.ForceQuery))
}

func ensureComfyUIAdmissionState(
	coordinator *comfyUICoordinator, req *http.Request, releaseTimeout time.Duration, allowSchedulerProbe bool,
) bool {
	if coordinator.snapshot().State != "unknown" {
		return true
	}
	ctx, cancel := context.WithTimeout(req.Context(), releaseTimeout)
	_, err := coordinator.reconcileInitial(ctx, allowSchedulerProbe)
	if errors.Is(err, errComfyUIAdmissionBlocked) {
		// Initial reconciliation is one-shot when its outcome may be ambiguous.
		// A later request may try again, but only by repeating the full queue,
		// /free, and VRAM verification—not by assuming the prior operation worked.
		_, err = coordinator.reconcile(ctx)
	}
	cancel()
	if errors.Is(err, errComfyUIServiceUnavailable) {
		err = coordinator.assumeInitialStopped()
	}
	return err == nil
}

func admitComfyUISchedulerPrompt(
	coordinator *comfyUICoordinator, req *http.Request, initialAllowed bool, recoveryTimeout time.Duration,
) (func(), bool) {
	leaseID, done, firstPrompt, err := coordinator.admitSchedulerPrompt(initialAllowed)
	if recoveryTimeout > 0 && errors.Is(err, errComfyUIAdmissionBlocked) {
		ctx, cancel := context.WithTimeout(req.Context(), recoveryTimeout)
		leaseID, done, firstPrompt, err = coordinator.recoverSchedulerHandoff(ctx)
		cancel()
	}
	if err == nil && firstPrompt {
		ctx := context.WithValue(req.Context(), comfyUILeaseActivationContextKey{}, comfyUILeaseActivation{
			coordinator: coordinator, leaseID: leaseID,
		})
		*req = *req.WithContext(ctx)
	}
	return done, err == nil
}

func admitCompetingModelRequest(
	coordinator *comfyUICoordinator, req *http.Request, releaseTimeout time.Duration,
) (func(), bool) {
	state := coordinator.snapshot()
	if !releaseComfyUIForModelRequest(coordinator, req, releaseTimeout, state) {
		return nil, false
	}
	// Reserve under the coordinator lock: another acquisition may have won
	// after verification. In that case no competing request is forwarded.
	if req.Context().Err() != nil {
		return nil, false
	}
	done, err := coordinator.reserveCompeting()
	return done, err == nil
}

func releaseComfyUIForModelRequest(
	coordinator *comfyUICoordinator, req *http.Request, releaseTimeout time.Duration, state comfyUICoordinatorStatus,
) bool {
	switch state.State {
	case "active", "draining", "releasing":
		ctx, cancel := context.WithTimeout(req.Context(), releaseTimeout)
		defer cancel()
		_, err := coordinator.release(ctx, state.LeaseID)
		if errors.Is(err, errComfyUIServiceUnavailable) {
			err = coordinator.assumeLeaseStopped(state.LeaseID)
		}
		return err == nil && ctx.Err() == nil
	case "released":
		return true
	default:
		return false
	}
}

func isComfyUIPathRequest(req *http.Request) bool {
	return req != nil && req.URL != nil &&
		(req.URL.Path == "/comfyui" || strings.HasPrefix(req.URL.Path, "/comfyui/"))
}

// isLlamaSwapReadOnlyRoute reports whether req is a GET to a llama-swap route
// that is demonstrably read-only and never enters model dispatch or starts a
// managed process. Verified against the local llama-swap reference route table
// (internal/server/server.go): the root redirect handler, the embedded UI
// static namespace (serveUI reads files only), and the metadata endpoints
// read configuration, build info, logs, metrics, or peer catalogs without
// process interaction. Anything else on a managed backend is unclassified and
// fails closed; do not widen this list without re-verifying the upstream
// handler.
func isLlamaSwapReadOnlyRoute(req *http.Request) bool {
	if req == nil || req.URL == nil || req.Method != http.MethodGet {
		return false
	}
	switch req.URL.Path {
	case "/", "/ui", "/api/ui/session", "/api/version", "/api/profiles", "/favicon.ico",
		"/v1/models", "/models", "/running", "/health", "/wol-health",
		"/metrics", "/logs", "/logs/stream",
		"/api/events", "/api/events/logs",
		"/api/metrics/activity", "/api/metrics/stats",
		"/api/metrics/overview", "/api/metrics/diagnostics",
		"/api/performance", "/api/hardware", "/api/tailcat", "/api/peers":
		return true
	}
	// Upstream registers GET /logs/stream/{logMonitorID...}: monitor IDs may
	// contain slashes, so any non-empty suffix is admitted here.
	if hasNonEmptySuffix(req.URL.Path, "/logs/stream/") ||
		hasSingleSegmentSuffix(req.URL.Path, "/api/captures/") {
		return true
	}
	return strings.HasPrefix(req.URL.Path, "/ui/")
}

// isLlamaSwapNonGPUControlRoute reports whether req is an exact POST to a
// llama-swap control that never starts or stops a managed process and must
// not wait behind a drain it could itself unblock: in-flight cancellation,
// peer catalog refresh, and the Help/agent MCP endpoint. The MCP handler is
// bounded to a fixed read-only registry (docs, sys facts, redacted config
// reads, embedded source reads) in the upstream reference; no provider there
// mutates processes. Exact method and single-segment path shape only.
func isLlamaSwapNonGPUControlRoute(req *http.Request) bool {
	if req == nil || req.URL == nil || req.Method != http.MethodPost {
		return false
	}
	if req.URL.Path == "/api/mcp" {
		return true
	}
	return hasExactTwoSegmentSuffix(req.URL.Path, "/api/inflight/", "cancel") ||
		hasExactTwoSegmentSuffix(req.URL.Path, "/api/peers/", "refresh")
}

// isAudioCppModelRoute reports whether req targets the llama-swap audio.cpp
// passthrough. The UI maps audiocpp_auto to /audiocpp/ and upstream registers
// /audiocpp (redirect) plus /audiocpp/{audioCppPath...}, which can start the
// fixed audiocpp_auto process. GET and POST in that exact namespace are
// classified as competing model dispatch so they release and reserve a lease;
// they never pass through unleased.
func isAudioCppModelRoute(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	if req.Method != http.MethodGet && req.Method != http.MethodPost {
		return false
	}
	return req.URL.Path == "/audiocpp" || strings.HasPrefix(req.URL.Path, "/audiocpp/")
}

// isLlamaSwapProcessControlRoute reports whether req is a llama-swap
// process/routing mutation: unload (all and per-model), pause, resume, or
// active-profile switch. These stop or reroute managed processes, so they
// race a new ComfyUI prompt. They are classified as competing work and
// forward only through the verified release-and-reserve path, never on a
// coordinator snapshot alone.
func isLlamaSwapProcessControlRoute(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	switch req.Method {
	case http.MethodGet:
		return req.URL.Path == "/unload"
	case http.MethodPost:
		switch req.URL.Path {
		case "/api/models/unload", "/api/models/pause", "/api/models/resume":
			return true
		}
		// Upstream registers POST /api/models/unload/{model...}: model IDs
		// may contain slashes, so any non-empty suffix is admitted here.
		return hasNonEmptySuffix(req.URL.Path, "/api/models/unload/")
	case http.MethodPut:
		return req.URL.Path == "/api/profiles/active"
	}
	return false
}

// hasSingleSegmentSuffix reports whether path is prefix plus exactly one
// non-empty segment with no further slashes.
func hasSingleSegmentSuffix(path, prefix string) bool {
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	rest := path[len(prefix):]
	return rest != "" && !strings.Contains(rest, "/")
}

// hasNonEmptySuffix reports whether path is prefix plus a non-empty suffix
// that may itself contain slashes, matching upstream Go 1.22 "{name...}"
// wildcard registrations.
func hasNonEmptySuffix(path, prefix string) bool {
	return strings.HasPrefix(path, prefix) && len(path) > len(prefix)
}

// hasExactTwoSegmentSuffix reports whether path is prefix plus exactly one
// non-empty segment plus exactly the given final segment.
func hasExactTwoSegmentSuffix(path, prefix, final string) bool {
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	rest := path[len(prefix):]
	segment := strings.Index(rest, "/")
	if segment <= 0 {
		return false
	}
	return rest[:segment] != "" && rest[segment+1:] == final
}

func isLlamaSwapModelRequest(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	if req.Method == http.MethodGet {
		switch req.URL.Path {
		case "/v1/audio/voices", "/sdapi/v1/loras", "/props", "/v1/realtime":
			return true
		}
		return strings.HasPrefix(req.URL.Path, "/upstream/")
	}
	if req.Method != http.MethodPost {
		return false
	}
	switch req.URL.Path {
	case "/v1/chat/completions", "/v1/responses", "/v1/completions", "/v1/messages",
		"/v1/messages/count_tokens", "/v1/embeddings", "/reranking", "/rerank", "/v1/rerank",
		"/v1/reranking", "/infill", "/completion", "/v1/audio/speech", "/v1/audio/voices",
		"/v1/images/generations", "/sdapi/v1/txt2img", "/sdapi/v1/img2img", "/v1/systemone",
		"/audioapi/v1/tasks/run", "/v/chat/completions", "/v/responses", "/v/completions",
		"/v/messages", "/v/messages/count_tokens", "/v/embeddings", "/v/rerank", "/v/reranking",
		"/v1/audio/transcriptions", "/v1/images/edits":
		return true
	default:
		return false
	}
}
