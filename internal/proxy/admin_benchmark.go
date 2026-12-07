package proxy

import (
	"errors"
	"mime"
	"net/http"
	"strings"
)

// adminBenchmarkPath is the admin-session BFF prefix for benchmark job
// control. Only job start and job cancel are exposed; every other subpath
// (including report, catalog, and token pass-throughs) is a 404.
const adminBenchmarkPath = "/admin/api/v1/benchmark"

// serveAdminBenchmark is the local admin-session BFF for benchmark job
// control. It requires an existing OIDC admin session holding the operate
// role, a same-origin CSRF-validated request, and a strict route allowlist
// (job start or job cancel only). Authorized requests dispatch directly to
// the same benchmark handlers the /benchmark/v1 surface uses; no bearer
// credential exists or is injected.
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
		strings.HasSuffix(req.URL.Path, benchmarkCancelSuffix):
		id := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, adminBenchmarkPath+"/jobs/"), benchmarkCancelSuffix)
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
	if err := validateAdminBenchmarkBody(req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.startBenchmarkJob(w, req)
}

func (r *Reloader) adminBenchmarkCancelJob(w http.ResponseWriter, req *http.Request, id string) {
	if req.ContentLength > 0 || len(req.TransferEncoding) != 0 {
		http.Error(w, "cancel request must not carry a body", http.StatusBadRequest)
		return
	}
	r.cancelBenchmarkJob(w, id)
}

// validateAdminBenchmarkBody shape-validates a job-start request without
// consuming the body: the authoritative strict decode happens in
// decodeBenchmarkJSON. This layer only rejects mis-shaped, oversized, or
// chunked requests early.
func validateAdminBenchmarkBody(req *http.Request) error {
	if req.Body == nil || req.ContentLength < 0 || req.ContentLength > maxBenchmarkJSONBytes ||
		len(req.TransferEncoding) != 0 {
		return errors.New("invalid benchmark request")
	}
	contentType, _, err := mime.ParseMediaType(req.Header.Get(contentTypeHeader))
	if err != nil || contentType != "application/json" {
		return errors.New("JSON request required")
	}
	return nil
}
