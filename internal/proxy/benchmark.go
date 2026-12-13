package proxy

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/benchmark"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/catalog"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
)

//go:embed benchmark_ui/index.html benchmark_ui/style.css benchmark_ui/app.js
var benchmarkAssets embed.FS

const maxBenchmarkJSONBytes = 8192

const (
	benchmarkJobsPath     = "/benchmark/v1/jobs"
	benchmarkJobsPrefix   = benchmarkJobsPath + "/"
	benchmarkCancelSuffix = "/cancel"
	benchmarkProfilesPath = "/benchmark/v1/experiments/profiles"
	benchmarkPreviewPath  = "/benchmark/v1/experiments/preview"
)

// benchmarkCatalogUnavailable is the fail-closed message used when the cached
// catalog cannot be resolved for benchmark model discovery or job starts.
const benchmarkCatalogUnavailable = "benchmark catalog unavailable"

type benchmarkRuntime struct {
	config         config.BenchmarkConfig
	diagnosticsKey string
	client         *benchmark.APIClient
	jobs           *benchmark.JobManager
}

func newBenchmarkRuntime(cfg config.Config, logger *slog.Logger) (*benchmarkRuntime, error) {
	if cfg.Benchmark == nil {
		return nil, nil
	}
	directory := cfg.Benchmark.ReportDirectory
	if err := validateBenchmarkDirectory(directory); err != nil {
		return nil, err
	}
	if cfg.Management != nil {
		if err := validateBenchmarkManagementDirectories(directory, cfg.Management); err != nil {
			return nil, err
		}
	}
	client, err := benchmark.NewAPIClient(cfg.Benchmark.ProxyOrigin, cfg.DiagnosticsAPIKey)
	if err != nil {
		return nil, err
	}
	jobs, err := benchmark.NewJobManager(context.Background(), directory, logger)
	if err != nil {
		return nil, err
	}
	return &benchmarkRuntime{config: *cfg.Benchmark, diagnosticsKey: cfg.DiagnosticsAPIKey, client: client, jobs: jobs}, nil
}

func benchmarkContainsPath(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// validateBenchmarkManagementDirectories verifies that the benchmark report
// directory does not overlap any management directory (targets, proposal store,
// or backup store). It is a no-op when management is nil.
func validateBenchmarkManagementDirectories(directory string, management *config.ManagementConfig) error {
	if management == nil {
		return nil
	}
	resolved, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return errors.New("benchmark report directory could not be resolved")
	}
	var paths []string
	for _, target := range management.Targets {
		paths = append(paths, target.Directory)
	}
	if management.ProposalStore != nil {
		paths = append(paths, management.ProposalStore.Directory)
	}
	if management.BackupStore != nil {
		paths = append(paths, management.BackupStore.Directory)
	}
	for _, path := range paths {
		other, err := filepath.EvalSymlinks(path)
		if err != nil {
			return errors.New("management directory could not be resolved for benchmark isolation")
		}
		if benchmarkContainsPath(resolved, other) || benchmarkContainsPath(other, resolved) {
			return errors.New("benchmark report directory overlaps a management directory")
		}
	}
	return nil
}

func (r *Reloader) serveBenchmark(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if req.URL.RawQuery != "" || req.URL.RawPath != "" || req.URL.ForceQuery || !sameBenchmarkOrigin(req) {
		http.Error(w, "invalid request origin or query", http.StatusForbidden)
		return
	}
	if req.Method == http.MethodGet && r.serveBenchmarkAsset(w, req) {
		return
	}
	if publicBenchmarkReadOnlyRequest(r.benchmark.config, req) {
		r.serveBenchmarkRuns(w)
		return
	}
	if !r.benchmarkAuthorized(w, req) {
		return
	}
	r.dispatchBenchmark(w, req)
}

// benchmarkRouteRole maps a benchmark request to the administrator role it
// requires. Job start and cancel require operate; every other protected
// request (GET reads and the compare POST) requires view.
func benchmarkRouteRole(req *http.Request) string {
	if req.Method == http.MethodPost && (req.URL.Path == benchmarkJobsPath ||
		(strings.HasPrefix(req.URL.Path, benchmarkJobsPrefix) && strings.HasSuffix(req.URL.Path, benchmarkCancelSuffix))) {
		return "operate"
	}
	return "view"
}

// benchmarkAuthorized applies the shared administrator session guard to the
// benchmark surface: an active session holding the role the route requires,
// and for non-GET requests the session CSRF token on a same-origin request.
// Denied roles are audited. The legacy benchmark bearer credential no longer
// authorizes anything.
func (r *Reloader) benchmarkAuthorized(w http.ResponseWriter, req *http.Request) bool {
	if r.adminAuth == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	if _, ok := r.adminAuth.sessionForRequest(req); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	if _, ok := r.adminAuth.RequireRole(req, benchmarkRouteRole(req)); !ok {
		r.auditDeniedAdminRole(req)
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	if req.Method != http.MethodGet && !r.adminAuth.RequireCSRF(req) {
		r.auditDeniedAdminRole(req)
		http.Error(w, "invalid CSRF token or origin", http.StatusForbidden)
		return false
	}
	return true
}

// dispatchBenchmark routes an already-authorized benchmark request to its
// handler. Route patterns and method checks are unchanged from the inline
// switch this replaced.
func (r *Reloader) dispatchBenchmark(w http.ResponseWriter, req *http.Request) {
	switch {
	case req.URL.Path == benchmarkJobsPath && req.Method == http.MethodPost:
		r.startBenchmarkJob(w, req)
	case strings.HasPrefix(req.URL.Path, benchmarkJobsPrefix):
		r.benchmarkJob(w, req)
	case req.URL.Path == "/benchmark/v1/runs" && req.Method == http.MethodGet:
		r.serveBenchmarkRuns(w)
	case req.URL.Path == "/benchmark/v1/runs/export" && req.Method == http.MethodPost:
		r.serveBenchmarkCSVExport(w, req)
	case strings.HasPrefix(req.URL.Path, "/benchmark/v1/runs/") && req.Method == http.MethodGet:
		r.serveBenchmarkRun(w, req)
	case req.URL.Path == "/benchmark/v1/compare" && req.Method == http.MethodPost:
		r.compareBenchmarkRuns(w, req)
	case req.URL.Path == "/benchmark/v1/catalog" && req.Method == http.MethodGet:
		r.serveBenchmarkCatalog(w, req)
	case req.URL.Path == benchmarkProfilesPath && req.Method == http.MethodGet:
		writeJSON(r.logger, w, http.StatusOK, map[string]any{"profiles": benchmark.ExperimentProfiles()})
	case req.URL.Path == benchmarkPreviewPath && req.Method == http.MethodPost:
		r.previewBenchmarkExperiment(w, req)
	default:
		http.NotFound(w, req)
	}
}

type benchmarkExperimentPreviewRequest struct {
	ProfileID      string                     `json:"profile_id"`
	Axes           []benchmark.ExperimentAxis `json:"axes"`
	CartesianOptIn bool                       `json:"cartesian_opt_in,omitempty"`
}

func (r *Reloader) previewBenchmarkExperiment(w http.ResponseWriter, req *http.Request) {
	var input benchmarkExperimentPreviewRequest
	if err := decodeBenchmarkJSON(req, &input); err != nil {
		http.Error(w, "invalid experiment preview request", http.StatusBadRequest)
		return
	}
	profile, ok := benchmark.ExperimentProfileByID(input.ProfileID)
	if !ok {
		http.Error(w, "unknown experiment profile", http.StatusBadRequest)
		return
	}
	profile.Axes = input.Axes
	profile.CartesianOptIn = input.CartesianOptIn
	preview, err := benchmark.PreviewExperimentProfile(profile)
	if err != nil {
		http.Error(w, "invalid experiment matrix", http.StatusBadRequest)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, preview)
}

type benchmarkCSVExportRequest struct {
	RunIDs []string `json:"run_ids"`
}

func (r *Reloader) serveBenchmarkCSVExport(w http.ResponseWriter, req *http.Request) {
	var input benchmarkCSVExportRequest
	if err := decodeBenchmarkJSON(req, &input); err != nil ||
		len(input.RunIDs) == 0 || len(input.RunIDs) > benchmark.MaxCSVRunIDs {
		http.Error(w, "invalid CSV export selection", http.StatusBadRequest)
		return
	}
	seen := make(map[string]bool, len(input.RunIDs))
	records := make([]benchmark.RunRecord, 0, len(input.RunIDs))
	for _, id := range input.RunIDs {
		if seen[id] {
			http.Error(w, "duplicate run in CSV export selection", http.StatusBadRequest)
			return
		}
		seen[id] = true
		record, err := benchmark.ReadRun(r.benchmark.config.ReportDirectory, id)
		if err != nil {
			r.benchmarkReportError(w, err)
			return
		}
		records = append(records, record)
	}
	data, err := benchmark.WriteBenchmarkCSV(records)
	if err != nil {
		http.Error(w, "benchmark CSV export exceeds a safety limit or contains invalid reports", http.StatusBadRequest)
		return
	}
	w.Header().Set(contentTypeHeader, "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="benchmark-runs-v1.csv"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (r *Reloader) serveBenchmarkRuns(w http.ResponseWriter) {
	runs, truncated, err := benchmark.ListRuns(r.benchmark.config.ReportDirectory)
	if err != nil {
		r.logger.Warn("benchmark report listing failed", "error", err)
		http.Error(w, "benchmark report listing failed", http.StatusInternalServerError)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, map[string]any{"runs": runs, "truncated": truncated})
}

func (r *Reloader) serveBenchmarkRun(w http.ResponseWriter, req *http.Request) {
	id := strings.TrimPrefix(req.URL.Path, "/benchmark/v1/runs/")
	record, err := benchmark.ReadRun(r.benchmark.config.ReportDirectory, id)
	if err != nil {
		r.benchmarkReportError(w, err)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, record)
}

func (r *Reloader) serveBenchmarkAsset(w http.ResponseWriter, req *http.Request) bool {
	var path, contentType string
	switch req.URL.Path {
	case "/benchmark":
		http.Redirect(w, req, "/benchmark/", http.StatusTemporaryRedirect)
		return true
	case "/benchmark/":
		path, contentType = "benchmark_ui/index.html", "text/html; charset=utf-8"
	case "/benchmark/style.css":
		path, contentType = "benchmark_ui/style.css", "text/css; charset=utf-8"
	case "/benchmark/app.js":
		path, contentType = "benchmark_ui/app.js", "text/javascript; charset=utf-8"
	default:
		return false
	}
	data, err := benchmarkAssets.ReadFile(path)
	if err != nil {
		r.logger.Error("benchmark UI asset unavailable", "error", err)
		http.Error(w, "benchmark UI unavailable", http.StatusInternalServerError)
		return true
	}
	if path == "benchmark_ui/index.html" {
		publicReadOnly := `data-public-read-only="false"`
		if r.benchmark.config.PublicReadOnly {
			publicReadOnly = `data-public-read-only="true"`
		}
		data = bytes.Replace(data, []byte(`data-public-read-only="false"`), []byte(publicReadOnly), 1)
	}
	w.Header().Set(contentTypeHeader, contentType)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if _, err := w.Write(data); err != nil {
		r.logger.Warn("benchmark UI response failed", "error", err)
	}
	return true
}

func publicBenchmarkReadOnlyRequest(config config.BenchmarkConfig, req *http.Request) bool {
	return config.PublicReadOnly && req.Method == http.MethodGet && req.URL.Path == "/benchmark/v1/runs" &&
		req.URL.RawQuery == "" && req.URL.RawPath == "" && req.URL.EscapedPath() == req.URL.Path
}

func sameBenchmarkOrigin(req *http.Request) bool {
	origins := req.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	origin, err := url.Parse(origins[0])
	return err == nil && origin != nil && (origin.Scheme == "http" || origin.Scheme == "https") &&
		origin.Host == req.Host && origin.User == nil && origin.Path == "" && origin.RawQuery == "" && origin.Fragment == ""
}

func decodeBenchmarkJSON(req *http.Request, dst any) error {
	contentType, _, err := mime.ParseMediaType(req.Header.Get(contentTypeHeader))
	if err != nil || contentType != contentTypeJSON || req.Header.Get("Content-Encoding") != "" || req.Body == nil {
		return errors.New("JSON request required")
	}
	data, err := io.ReadAll(io.LimitReader(req.Body, maxBenchmarkJSONBytes+1))
	if err != nil || len(data) > maxBenchmarkJSONBytes {
		return errors.New("request is unavailable or too large")
	}
	if err := validateManagementJSON(data); err != nil {
		return errors.New("invalid JSON request")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return errors.New("invalid JSON request")
	}
	return nil
}

// resolveBenchmarkRequestModel maps the requested benchmark model to exactly
// one canonical public ID using the cached catalog. Public IDs, local IDs, and
// advertised aliases all resolve to the canonical row; zero matches and
// multiple distinct canonical matches are client errors.
func resolveBenchmarkRequestModel(backendModels []catalog.BackendModel, backend, model string) (string, error) {
	ids, resolved := resolveModelFilterIDs(backendModels, backend, model)
	if resolved != "" {
		return resolved, nil
	}
	if len(ids) > 1 {
		return "", errors.New("ambiguous model: multiple catalog matches")
	}
	return "", errors.New("model not found in catalog")
}

// benchmarkCatalogBackendModels returns the cached catalog snapshot from the
// active handler. It fails closed when the reloader state, handler, or catalog
// service is unavailable so job requests resolve models from real evidence.
func (r *Reloader) benchmarkCatalogBackendModels() ([]catalog.BackendModel, error) {
	state := r.state.Load()
	if state == nil {
		return nil, errors.New(benchmarkCatalogUnavailable)
	}
	handler, ok := state.handler.(*Handler)
	if !ok || handler.catalog == nil {
		return nil, errors.New(benchmarkCatalogUnavailable)
	}
	return handler.catalog.BackendModels(), nil
}

// benchmarkCatalogPublicModel is one projected model entry in the benchmark
// discovery contract: the canonical public ID only.
type benchmarkCatalogPublicModel struct {
	PublicID string `json:"public_id"`
}

// benchmarkCatalogBackendEntry is one projected backend in the benchmark
// discovery contract. FetchedAt is null when the cached backend has never been
// successfully fetched. Models is never null; it is empty when no row carries
// a nonempty local ID.
type benchmarkCatalogBackendEntry struct {
	BackendID string                        `json:"backend_id"`
	Prefix    string                        `json:"prefix"`
	FetchedAt *time.Time                    `json:"fetched_at"`
	Models    []benchmarkCatalogPublicModel `json:"models"`
}

// benchmarkCatalogProjection converts cached backend catalog snapshots into
// the benchmark discovery contract. Only the canonical public ID (prefix plus
// local ID) of each row with a nonempty local ID is exposed; llama-swap
// duplicate alias rows are skipped so the selector lists canonical IDs only.
// No upstream metadata or aliases are included, and no IDs are inferred.
func benchmarkCatalogProjection(backendModels []catalog.BackendModel) []benchmarkCatalogBackendEntry {
	result := make([]benchmarkCatalogBackendEntry, 0, len(backendModels))
	for _, backend := range backendModels {
		models := make([]benchmarkCatalogPublicModel, 0, len(backend.Models))
		for _, model := range backend.Models {
			if catalog.IsAliasModelRow(model) {
				continue
			}
			id, ok := model["id"].(string)
			if !ok || id == "" {
				continue
			}
			models = append(models, benchmarkCatalogPublicModel{PublicID: backend.Prefix + id})
		}
		entry := benchmarkCatalogBackendEntry{
			BackendID: backend.BackendID,
			Prefix:    backend.Prefix,
			Models:    models,
		}
		if !backend.FetchedAt.IsZero() {
			fetchedAt := backend.FetchedAt.UTC()
			entry.FetchedAt = &fetchedAt
		}
		result = append(result, entry)
	}
	return result
}

// serveBenchmarkCatalog returns the projected cached catalog for benchmark
// model discovery. It makes no upstream requests and fails closed like job
// starts when the active catalog is unavailable.
func (r *Reloader) serveBenchmarkCatalog(w http.ResponseWriter, req *http.Request) {
	backendModels, err := r.benchmarkCatalogBackendModels()
	if err != nil {
		r.logger.Warn(benchmarkCatalogUnavailable, "error", err)
		http.Error(w, benchmarkCatalogUnavailable, http.StatusServiceUnavailable)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, map[string]any{"backends": benchmarkCatalogProjection(backendModels)})
}

func (r *Reloader) startBenchmarkJob(w http.ResponseWriter, req *http.Request) {
	options, err := decodeBenchmarkJobRequest(req, r.benchmark.client)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	backendModels, err := r.benchmarkCatalogBackendModels()
	if err != nil {
		r.logger.Warn(benchmarkCatalogUnavailable, "error", err)
		http.Error(w, benchmarkCatalogUnavailable, http.StatusServiceUnavailable)
		return
	}
	model, err := resolveBenchmarkRequestModel(backendModels, options.Backend, options.Model)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	options.Model = model
	job, err := r.benchmark.jobs.Start(options)
	if err != nil {
		if errors.Is(err, benchmark.ErrJobActive) {
			http.Error(w, "benchmark job already active", http.StatusConflict)
		} else if errors.Is(err, benchmark.ErrJobStopped) {
			http.Error(w, "benchmark service stopped", http.StatusServiceUnavailable)
		} else {
			http.Error(w, "invalid or unauthorized benchmark request", http.StatusBadRequest)
		}
		return
	}
	writeJSON(r.logger, w, http.StatusAccepted, job)
}

// benchmarkJobRequest is the decoded JSON body for starting a benchmark job.
type benchmarkJobRequest struct {
	Backend                      string                   `json:"backend"`
	Model                        string                   `json:"model"`
	WorkloadMode                 benchmark.WorkloadMode   `json:"workload_mode"`
	PromptTargetTokens           *int                     `json:"prompt_target_tokens"`
	NeedlePosition               *float64                 `json:"needle_position"`
	CorpusStyle                  string                   `json:"corpus_style"`
	Seed                         *int64                   `json:"seed"`
	Temperature                  *float64                 `json:"temperature"`
	TopP                         *float64                 `json:"top_p"`
	MaxOutput                    *int                     `json:"max_output_tokens"`
	Repetitions                  *int                     `json:"repetitions"`
	CacheState                   benchmark.CacheState     `json:"cache_state"`
	TimeBudgetSeconds            *int                     `json:"time_budget_seconds"`
	TokenBudget                  *int                     `json:"token_budget"`
	AllowInterference            bool                     `json:"allow_interference"`
	AllowStressWorkload          bool                     `json:"allow_stress_workload"`
	AllowUnknownVisionCapability bool                     `json:"allow_unknown_vision_capability"`
	Streaming                    bool                     `json:"streaming"`
	ToolChoice                   benchmark.ToolChoiceMode `json:"tool_choice,omitempty"`
	WorkloadSkips                []benchmarkWorkloadSkip  `json:"workload_skips"`
}

type benchmarkWorkloadSkip struct {
	Workload string               `json:"workload"`
	Reason   benchmark.SkipReason `json:"reason"`
	Evidence string               `json:"evidence"`
}

// decodeBenchmarkJobRequest decodes the job request body and constructs the
// benchmark RunOptions with defaults and validated overrides. Any returned
// error is a client error (HTTP 400) suitable for http.Error with err.Error().
func decodeBenchmarkJobRequest(req *http.Request, client *benchmark.APIClient) (benchmark.RunOptions, error) {
	var input benchmarkJobRequest
	if err := decodeBenchmarkJSON(req, &input); err != nil {
		return benchmark.RunOptions{}, err
	}
	mode, err := normalizeBenchmarkWorkloadMode(input.WorkloadMode)
	if err != nil {
		return benchmark.RunOptions{}, err
	}
	if !validBenchmarkToolChoice(mode, input.ToolChoice) {
		return benchmark.RunOptions{}, errors.New("invalid tool_choice for workload mode")
	}
	if err := validateBenchmarkWorkloadSkips(mode, input.WorkloadSkips); err != nil {
		return benchmark.RunOptions{}, err
	}
	options := benchmark.RunOptions{
		Client:                       client,
		Backend:                      input.Backend,
		Model:                        input.Model,
		TopP:                         1,
		MaxOutput:                    64,
		Repetitions:                  1,
		CacheState:                   benchmark.CacheUnknown,
		TimeBudget:                   benchmark.MaxRunDuration,
		TokenBudget:                  benchmark.MaxTotalTokenBudget,
		AllowInterference:            input.AllowInterference,
		WorkloadMode:                 mode,
		Streaming:                    input.Streaming,
		AllowUnknownVisionCapability: input.AllowUnknownVisionCapability,
		ToolChoice:                   input.ToolChoice,
	}
	for _, skip := range input.WorkloadSkips {
		options.WorkloadSkips = append(options.WorkloadSkips, benchmark.WorkloadSkip{
			Workload: skip.Workload, Reason: skip.Reason, Evidence: skip.Evidence,
		})
	}
	if err := applyBenchmarkWorkloadMode(&options, mode, &input); err != nil {
		return benchmark.RunOptions{}, err
	}
	applyBenchmarkSamplingOverrides(&options, &input)
	if err := applyBenchmarkTimeBudget(&options, input.TimeBudgetSeconds); err != nil {
		return benchmark.RunOptions{}, err
	}
	if input.TokenBudget != nil {
		options.TokenBudget = *input.TokenBudget
	}
	if err := validateBenchmarkLimits(options); err != nil {
		return benchmark.RunOptions{}, err
	}
	return options, nil
}

func validBenchmarkToolChoice(mode benchmark.WorkloadMode, choice benchmark.ToolChoiceMode) bool {
	return choice.Valid() && (choice == "" || mode == benchmark.WorkloadStandard)
}

func validateBenchmarkWorkloadSkips(mode benchmark.WorkloadMode, skips []benchmarkWorkloadSkip) error {
	if len(skips) == 0 {
		return nil
	}
	if mode != benchmark.WorkloadStandard {
		return errors.New("workload skips are only valid in standard mode")
	}
	known := make(map[string]bool)
	for _, descriptor := range benchmark.StandardWorkloadDescriptors() {
		known[descriptor.Name] = true
	}
	seen := make(map[string]bool, len(skips))
	for _, skip := range skips {
		if !known[skip.Workload] || seen[skip.Workload] ||
			(skip.Reason != benchmark.SkipReasonUnsupportedWorkload &&
				skip.Reason != benchmark.SkipReasonOperatorExcluded) ||
			skip.Evidence == "" || len(skip.Evidence) > benchmark.MaxWorkloadSkipEvidenceBytes ||
			!utf8.ValidString(skip.Evidence) {
			return errors.New("invalid workload skip")
		}
		seen[skip.Workload] = true
	}
	return nil
}

// benchmarkRetrievalFieldsPresent reports whether any retrieval-specific
// request field was supplied.
func benchmarkRetrievalFieldsPresent(input *benchmarkJobRequest) bool {
	return input.PromptTargetTokens != nil || input.NeedlePosition != nil ||
		input.CorpusStyle != "" || input.Seed != nil
}

// applyBenchmarkWorkloadMode enforces mode-specific settings and populates
// bounded workload options. Fixed-mode repetitions are pinned server-side.
func applyBenchmarkWorkloadMode(options *benchmark.RunOptions, mode benchmark.WorkloadMode, input *benchmarkJobRequest) error {
	switch mode {
	case benchmark.WorkloadStandard, benchmark.WorkloadGeneration:
		return validateStandardWorkloadMode(input)
	case benchmark.WorkloadRetrieval:
		return applyRetrievalWorkloadMode(options, input)
	case benchmark.WorkloadStress:
		return applyStressWorkloadMode(options, input)
	case benchmark.WorkloadCacheSequence:
		return applyCacheSequenceWorkloadMode(options, input)
	case benchmark.WorkloadVision:
		return applyVisionWorkloadMode(options, input)
	default:
		return errors.New("invalid workload mode")
	}
}

func applyVisionWorkloadMode(options *benchmark.RunOptions, input *benchmarkJobRequest) error {
	if benchmarkRetrievalFieldsPresent(input) || input.AllowStressWorkload {
		return errors.New("vision workload does not accept retrieval settings or stress acknowledgement")
	}
	if !input.AllowUnknownVisionCapability {
		return errors.New("vision workload requires explicit acknowledgement that capability is unknown")
	}
	if input.Streaming {
		return errors.New("vision workload does not support streaming")
	}
	if input.MaxOutput != nil && (*input.MaxOutput < 1 || *input.MaxOutput > benchmark.MaxVisionOutputTokens) {
		return fmt.Errorf("vision output limit must not exceed %d tokens", benchmark.MaxVisionOutputTokens)
	}
	options.MaxOutput = benchmark.MaxVisionOutputTokens
	options.Repetitions = 1
	options.AllowUnknownVisionCapability = true
	return nil
}

// validateStandardWorkloadMode rejects retrieval fields and stress
// acknowledgements in standard and generation modes.
func validateStandardWorkloadMode(input *benchmarkJobRequest) error {
	if benchmarkRetrievalFieldsPresent(input) {
		return errors.New("retrieval settings require retrieval workload mode")
	}
	if input.AllowStressWorkload {
		return errors.New("stress acknowledgement requires stress workload mode")
	}
	return nil
}

// applyRetrievalWorkloadMode requires all retrieval fields and populates the
// bounded retrieval options.
func applyRetrievalWorkloadMode(options *benchmark.RunOptions, input *benchmarkJobRequest) error {
	if input.AllowStressWorkload {
		return errors.New("stress acknowledgement requires stress workload mode")
	}
	if input.PromptTargetTokens == nil || input.NeedlePosition == nil ||
		input.CorpusStyle == "" || input.Seed == nil {
		return errors.New("retrieval settings are required")
	}
	options.Retrieval = &benchmark.RetrievalOptions{
		Seed:            *input.Seed,
		Corpus:          input.CorpusStyle,
		TargetTokens:    *input.PromptTargetTokens,
		Position:        *input.NeedlePosition,
		MaxRequestBytes: benchmark.MaxRetrievalRequestBytes,
	}
	return nil
}

// applyStressWorkloadMode enforces the explicit stress-load acknowledgement and
// pins the fixed stress repetition count.
func applyStressWorkloadMode(options *benchmark.RunOptions, input *benchmarkJobRequest) error {
	if benchmarkRetrievalFieldsPresent(input) {
		return errors.New("retrieval settings require retrieval workload mode")
	}
	if !input.AllowStressWorkload {
		return errors.New("stress workload requires explicit stress-load acknowledgement")
	}
	if input.Repetitions != nil && *input.Repetitions != benchmark.StressRepetitions {
		return fmt.Errorf("stress workload uses exactly %d repetitions", benchmark.StressRepetitions)
	}
	options.AllowStressWorkload = true
	options.Repetitions = benchmark.StressRepetitions
	return nil
}

// applyCacheSequenceWorkloadMode rejects stress acknowledgements and pins the
// fixed cache-sequence repetition count.
func applyCacheSequenceWorkloadMode(options *benchmark.RunOptions, input *benchmarkJobRequest) error {
	if benchmarkRetrievalFieldsPresent(input) {
		return errors.New("retrieval settings require retrieval workload mode")
	}
	if input.AllowStressWorkload {
		return errors.New("stress acknowledgement requires stress workload mode")
	}
	if input.Repetitions != nil && *input.Repetitions != benchmark.CacheSequenceRepetitions {
		return fmt.Errorf("cache sequence uses exactly %d repetitions", benchmark.CacheSequenceRepetitions)
	}
	options.Repetitions = benchmark.CacheSequenceRepetitions
	return nil
}

// applyBenchmarkSamplingOverrides applies each optional sampling, cache, and
// repetition override that the client supplied.
func applyBenchmarkSamplingOverrides(options *benchmark.RunOptions, input *benchmarkJobRequest) {
	if input.Temperature != nil {
		options.Temperature = *input.Temperature
	}
	if input.TopP != nil {
		options.TopP = *input.TopP
	}
	if input.MaxOutput != nil {
		options.MaxOutput = *input.MaxOutput
	}
	if input.Repetitions != nil {
		options.Repetitions = *input.Repetitions
	}
	if input.CacheState != "" {
		options.CacheState = input.CacheState
	}
}

// applyBenchmarkTimeBudget validates an optional client time budget and sets
// it on options when within bounds.
func applyBenchmarkTimeBudget(options *benchmark.RunOptions, seconds *int) error {
	if seconds == nil {
		return nil
	}
	if *seconds < 1 || *seconds > int(benchmark.MaxRunDuration/time.Second) {
		return errors.New("invalid time budget")
	}
	options.TimeBudget = time.Duration(*seconds) * time.Second
	return nil
}

// validateBenchmarkLimits enforces the positivity floor and repetition cap on
// the assembled options.
func validateBenchmarkLimits(options benchmark.RunOptions) error {
	if options.MaxOutput < 1 || options.Repetitions < 1 || options.TokenBudget < 1 {
		return errors.New("benchmark limits must be positive")
	}
	if options.WorkloadMode == benchmark.WorkloadStress {
		if options.Repetitions != benchmark.StressRepetitions {
			return fmt.Errorf("stress workload uses exactly %d repetitions", benchmark.StressRepetitions)
		}
	} else if options.Repetitions > benchmark.MaxRepetitions {
		return errors.New("repetitions exceeds maximum allowed value")
	}
	if options.WorkloadMode == benchmark.WorkloadVision &&
		(options.Repetitions != 1 || options.MaxOutput > benchmark.MaxVisionOutputTokens) {
		return errors.New("vision workload uses exactly one repetition and at most 32 output tokens")
	}
	return nil
}

func normalizeBenchmarkWorkloadMode(mode benchmark.WorkloadMode) (benchmark.WorkloadMode, error) {
	switch mode {
	case "", benchmark.WorkloadStandard:
		return benchmark.WorkloadStandard, nil
	case benchmark.WorkloadRetrieval:
		return benchmark.WorkloadRetrieval, nil
	case benchmark.WorkloadGeneration:
		return benchmark.WorkloadGeneration, nil
	case benchmark.WorkloadStress:
		return benchmark.WorkloadStress, nil
	case benchmark.WorkloadCacheSequence:
		return benchmark.WorkloadCacheSequence, nil
	case benchmark.WorkloadVision:
		return benchmark.WorkloadVision, nil
	default:
		return "", errors.New("invalid workload mode")
	}
}

func (r *Reloader) benchmarkJob(w http.ResponseWriter, req *http.Request) {
	id := strings.TrimPrefix(req.URL.Path, benchmarkJobsPrefix)
	if req.Method == http.MethodPost && strings.HasSuffix(id, benchmarkCancelSuffix) {
		r.cancelBenchmarkJob(w, strings.TrimSuffix(id, benchmarkCancelSuffix))
		return
	}
	if req.Method != http.MethodGet {
		http.NotFound(w, req)
		return
	}
	var job benchmark.JobStatus
	var err error
	if id == "current" {
		job, err = r.benchmark.jobs.Current()
	} else {
		job, err = r.benchmark.jobs.Status(id)
	}
	if err != nil {
		http.Error(w, "benchmark job unavailable", http.StatusNotFound)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, job)
}

// cancelBenchmarkJob cancels the job with the given ID and reports the
// cancel-requested state. The status re-verifies the request ID against the
// manager-held job. If cancellation completed and a different job became
// active in the interim, the ID no longer matches and the fixed conflict
// response is returned instead of echoing a stale or foreign ID. The echoed
// value comes from the manager's JobStatus, not the request path.
func (r *Reloader) cancelBenchmarkJob(w http.ResponseWriter, id string) {
	if err := r.benchmark.jobs.Cancel(id); err != nil {
		http.Error(w, "benchmark job unavailable or finished", http.StatusConflict)
		return
	}
	job, err := r.benchmark.jobs.Status(id)
	if err != nil {
		http.Error(w, "benchmark job unavailable or finished", http.StatusConflict)
		return
	}
	writeJSON(r.logger, w, http.StatusAccepted, map[string]string{"job_id": job.ID, "state": "cancel_requested"})
}

func (r *Reloader) compareBenchmarkRuns(w http.ResponseWriter, req *http.Request) {
	var input struct {
		Baseline  string `json:"baseline"`
		Candidate string `json:"candidate"`
	}
	if err := decodeBenchmarkJSON(req, &input); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	baseline, err := benchmark.ReadRun(r.benchmark.config.ReportDirectory, input.Baseline)
	if err != nil {
		r.benchmarkReportError(w, err)
		return
	}
	candidate, err := benchmark.ReadRun(r.benchmark.config.ReportDirectory, input.Candidate)
	if err != nil {
		r.benchmarkReportError(w, err)
		return
	}
	comparison, err := benchmark.Compare(baseline, candidate)
	if err != nil {
		r.logger.Warn("benchmark comparison failed", "error", err)
		http.Error(w, "benchmark reports cannot be compared", http.StatusBadRequest)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, comparison)
}

func (r *Reloader) benchmarkReportError(w http.ResponseWriter, err error) {
	if errors.Is(err, benchmark.ErrRunNotFound) {
		http.Error(w, "benchmark report not found", http.StatusNotFound)
		return
	}
	r.logger.Warn("benchmark report read failed", "error", err)
	http.Error(w, "benchmark report could not be read", http.StatusInternalServerError)
}
