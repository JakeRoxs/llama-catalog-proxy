package proxy

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
)

// adminBenchmarkPath is the admin-session BFF prefix for benchmark job
// control. Only job start and job cancel are exposed; every other subpath
// (including report, catalog, and token pass-throughs) is a 404.
const adminBenchmarkPath = "/admin/api/v1/benchmark"

const adminBenchmarkCancelSuffix = "/cancel"

// serveAdminBenchmark is the local admin-session BFF for benchmark job
// control. It requires an existing OIDC admin session holding the operate
// role, a same-origin CSRF-validated request, and a strict route allowlist
// (job start or job cancel only). The benchmark bearer token is injected
// server-side into an in-process call to the existing benchmark handler; it
// never appears in browser-visible request or response data.
func (r *Reloader) serveAdminBenchmark(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if _, ok := r.adminAuth.sessionForRequest(req); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if _, ok := r.adminAuth.RequireRole(req, "operate"); !ok {
		r.auditDeniedAdminRole(req)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if !r.adminAuth.RequireCSRF(req) {
		r.auditDeniedAdminRole(req)
		http.Error(w, "invalid CSRF token or origin", http.StatusForbidden)
		return
	}
	if r.benchmark == nil {
		http.NotFound(w, req)
		return
	}
	if req.URL.RawQuery != "" || req.URL.RawPath != "" || req.URL.ForceQuery {
		http.Error(w, "invalid benchmark request", http.StatusBadRequest)
		return
	}
	switch {
	case req.URL.Path == adminBenchmarkPath+"/jobs" && req.Method == http.MethodPost:
		r.adminBenchmarkStartJob(w, req)
	case req.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, adminBenchmarkPath+"/jobs/") &&
		strings.HasSuffix(req.URL.Path, adminBenchmarkCancelSuffix):
		id := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, adminBenchmarkPath+"/jobs/"), adminBenchmarkCancelSuffix)
		if !validAdminBenchmarkJobID(id) {
			http.NotFound(w, req)
			return
		}
		r.adminBenchmarkCancelJob(w, req, id)
	default:
		http.NotFound(w, req)
	}
}

// validAdminBenchmarkJobID reports whether id matches the exact shape the
// benchmark job manager produces ("job-" plus 32 lowercase hex characters),
// so no arbitrary path segment can be forwarded to the benchmark handler.
func validAdminBenchmarkJobID(id string) bool {
	if !strings.HasPrefix(id, "job-") {
		return false
	}
	rest := id[len("job-"):]
	if len(rest) != 32 {
		return false
	}
	for _, ch := range []byte(rest) {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}

func (r *Reloader) adminBenchmarkStartJob(w http.ResponseWriter, req *http.Request) {
	body, err := readAdminBenchmarkBody(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.adminBenchmarkForward(w, req, "/benchmark/v1/jobs", body)
}

func (r *Reloader) adminBenchmarkCancelJob(w http.ResponseWriter, req *http.Request, id string) {
	if req.ContentLength > 0 || len(req.TransferEncoding) != 0 {
		http.Error(w, "cancel request must not carry a body", http.StatusBadRequest)
		return
	}
	r.adminBenchmarkForward(w, req, "/benchmark/v1/jobs/"+id+adminBenchmarkCancelSuffix, nil)
}

// readAdminBenchmarkBody bounds and shape-validates a job-start JSON body
// before it is forwarded. The internal benchmark handler performs the
// authoritative strict decode; this layer only rejects oversized, mis-typed,
// or chunked requests early.
func readAdminBenchmarkBody(req *http.Request) ([]byte, error) {
	if req.Body == nil || req.ContentLength < 0 || req.ContentLength > maxBenchmarkJSONBytes ||
		len(req.TransferEncoding) != 0 {
		return nil, errors.New("invalid benchmark request")
	}
	contentType, _, err := mime.ParseMediaType(req.Header.Get(contentTypeHeader))
	if err != nil || contentType != "application/json" {
		return nil, errors.New("JSON request required")
	}
	data, err := io.ReadAll(io.LimitReader(req.Body, maxBenchmarkJSONBytes+1))
	if err != nil || len(data) > maxBenchmarkJSONBytes {
		return nil, errors.New("request is unavailable or too large")
	}
	return data, nil
}

// adminBenchmarkForward invokes the existing benchmark handler in-process
// with the configured benchmark bearer injected server-side. Only the status
// code, Content-Type, and body cross the BFF boundary back to the browser;
// the bearer never leaves the server.
func (r *Reloader) adminBenchmarkForward(w http.ResponseWriter, req *http.Request, path string, body []byte) {
	internal := httptest.NewRequest(http.MethodPost, "http://internal"+path, bytes.NewReader(body))
	internal.Header.Set("Authorization", "Bearer "+r.benchmark.config.Token)
	internal.Header.Set(contentTypeHeader, "application/json")
	recorder := httptest.NewRecorder()
	r.serveBenchmark(recorder, internal)
	if contentType := recorder.Header().Get(contentTypeHeader); contentType != "" {
		w.Header().Set(contentTypeHeader, contentType)
	}
	w.WriteHeader(recorder.Code)
	if _, err := w.Write(recorder.Body.Bytes()); err != nil {
		r.logger.Warn("admin benchmark response write failed", "error", err)
	}
}
