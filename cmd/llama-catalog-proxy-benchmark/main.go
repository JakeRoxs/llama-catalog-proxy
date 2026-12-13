package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/benchmark"
)

const flagMaxOutputTokens = "max-output-tokens"

func main() {
	if err := execute(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "benchmark:", err)
		os.Exit(1)
	}
}

func execute(args []string) error {
	if len(args) == 0 {
		return errors.New("expected run or compare subcommand")
	}
	switch args[0] {
	case "run":
		return runCommand(args[1:])
	case "compare":
		return compareCommand(args[1:])
	default:
		return errors.New("expected run or compare subcommand")
	}
}

func runCommand(args []string) error {
	directory, err := reportDirectory()
	if err != nil {
		return err
	}
	return runCommandWithDir(args, directory)
}

type runCommandOptions struct {
	endpoint           string
	backend            string
	model              string
	repetitions        int
	temperature        float64
	topP               float64
	maxOutput          int
	tokenBudget        int
	timeBudget         time.Duration
	cacheState         benchmark.CacheState
	allowInterference  bool
	allowStress        bool
	allowUnknownVision bool
	streaming          bool
	workloadMode       benchmark.WorkloadMode
	toolChoice         benchmark.ToolChoiceMode
	retrieval          *benchmark.RetrievalOptions
	workloadSkips      []benchmark.WorkloadSkip
}

// workloadSkipFlag collects repeatable --workload-skip entries. Each value is
// validated at parse time so an invalid declaration fails before any client or
// network activity. The format is WORKLOAD:REASON:EVIDENCE; evidence is the
// remainder of the value so it may itself contain ':' and other delimiters.
type workloadSkipFlag struct {
	skips []benchmark.WorkloadSkip
	seen  map[string]bool
}

func (f *workloadSkipFlag) String() string { return "" }

func (f *workloadSkipFlag) Set(value string) error {
	parts := strings.SplitN(value, ":", 3)
	if len(parts) != 3 {
		return errors.New("workload skip must be formatted as WORKLOAD:REASON:EVIDENCE")
	}
	workload, reason, evidence := parts[0], parts[1], parts[2]
	if workload == "" || reason == "" || evidence == "" {
		return errors.New("workload skip must specify a workload, a reason, and evidence")
	}
	if !isKnownWorkloadSkipName(workload) {
		return fmt.Errorf("workload skip names an unknown workload %q", workload)
	}
	if reason != string(benchmark.SkipReasonUnsupportedWorkload) &&
		reason != string(benchmark.SkipReasonOperatorExcluded) {
		return errors.New("workload skip reason must be unsupported_workload or operator_excluded")
	}
	if !utf8.ValidString(evidence) {
		return errors.New("workload skip evidence must be valid UTF-8")
	}
	if len(evidence) > benchmark.MaxWorkloadSkipEvidenceBytes {
		return fmt.Errorf("workload skip evidence exceeds %d bytes", benchmark.MaxWorkloadSkipEvidenceBytes)
	}
	if f.seen == nil {
		f.seen = make(map[string]bool)
	}
	if f.seen[workload] {
		return errors.New("duplicate workload skip")
	}
	f.seen[workload] = true
	f.skips = append(f.skips, benchmark.WorkloadSkip{
		Workload: workload,
		Reason:   benchmark.SkipReason(reason),
		Evidence: evidence,
	})
	return nil
}

// isKnownWorkloadSkipName checks the workload name against the exported
// standard registry. The CLI never infers workload identity from skip text.
func isKnownWorkloadSkipName(name string) bool {
	for _, descriptor := range benchmark.StandardWorkloadDescriptors() {
		if descriptor.Name == name {
			return true
		}
	}
	return false
}

const (
	flagSeed               = "seed"
	flagCorpusStyle        = "corpus-style"
	flagPromptTargetTokens = "prompt-target-tokens"
	flagNeedlePosition     = "needle-position"
)

// retrievalFlags lists the CLI flag names that are only valid in retrieval mode.
var retrievalFlags = []string{flagSeed, flagCorpusStyle, flagPromptTargetTokens, flagNeedlePosition}

func validateStandardModeOptions(provided map[string]bool, allowStress *bool) error {
	if provided[flagSeed] || provided[flagCorpusStyle] || provided[flagPromptTargetTokens] || provided[flagNeedlePosition] {
		return errors.New("retrieval settings require --workload-mode=retrieval")
	}
	if *allowStress {
		return errors.New("--allow-stress-workload requires --workload-mode=stress")
	}
	return nil
}

func validateRetrievalModeOptions(provided map[string]bool, allowStress *bool) error {
	if *allowStress {
		return errors.New("--allow-stress-workload requires --workload-mode=stress")
	}
	for _, name := range retrievalFlags {
		if !provided[name] {
			return fmt.Errorf("--%s is required in retrieval mode", name)
		}
	}
	return nil
}

func validateStressModeOptions(provided map[string]bool, allowStress *bool) error {
	if !*allowStress {
		return errors.New("stress workload requires --allow-stress-workload")
	}
	if provided["repetitions"] {
		return errors.New("stress workload uses a fixed repetition count; do not set --repetitions")
	}
	if provided[flagSeed] || provided[flagCorpusStyle] || provided[flagPromptTargetTokens] || provided[flagNeedlePosition] {
		return errors.New("retrieval settings require --workload-mode=retrieval")
	}
	return nil
}

func validateCacheSequenceModeOptions(provided map[string]bool, allowStress *bool) error {
	if *allowStress {
		return errors.New("--allow-stress-workload requires --workload-mode=stress")
	}
	if provided["repetitions"] {
		return errors.New("cache sequence uses a fixed repetition count; do not set --repetitions")
	}
	if provided[flagSeed] || provided[flagCorpusStyle] || provided[flagPromptTargetTokens] || provided[flagNeedlePosition] {
		return errors.New("retrieval settings require --workload-mode=retrieval")
	}
	return nil
}

func validateWorkloadMode(mode benchmark.WorkloadMode, provided map[string]bool, allowStress, allowUnknownVision *bool) error {
	switch mode {
	case benchmark.WorkloadStandard, benchmark.WorkloadGeneration:
		return validateStandardModeOptions(provided, allowStress)
	case benchmark.WorkloadRetrieval:
		return validateRetrievalModeOptions(provided, allowStress)
	case benchmark.WorkloadStress:
		return validateStressModeOptions(provided, allowStress)
	case benchmark.WorkloadCacheSequence:
		return validateCacheSequenceModeOptions(provided, allowStress)
	case benchmark.WorkloadVision:
		if !*allowUnknownVision {
			return errors.New("vision mode requires --allow-unknown-vision-capability")
		}
		if *allowStress {
			return errors.New("--allow-stress-workload requires --workload-mode=stress")
		}
		if provided["repetitions"] {
			return errors.New("vision workload uses exactly one request; do not set --repetitions")
		}
		if provided["stream"] {
			return errors.New("vision mode does not support --stream")
		}
		if provided[flagSeed] || provided[flagCorpusStyle] || provided[flagPromptTargetTokens] || provided[flagNeedlePosition] {
			return errors.New("retrieval settings require --workload-mode=retrieval")
		}
		return nil
	default:
		return errors.New("workload mode must be standard, retrieval, generation, stress, cache-sequence, or vision")
	}
}

func validateCacheState(cacheState string) (benchmark.CacheState, error) {
	cache := benchmark.CacheState(cacheState)
	switch cache {
	case benchmark.CacheUnknown, benchmark.CacheCold, benchmark.CacheWarm:
		return cache, nil
	default:
		return "", errors.New("cache state must be unknown, warm, or cold")
	}
}

func validatePositiveLimits(repetitions, maxOutput, tokenBudget int, timeBudget time.Duration) error {
	if repetitions < 1 || maxOutput < 1 || tokenBudget < 1 || timeBudget <= 0 {
		return errors.New("repetitions, output-token limit, token budget, and time budget must be positive")
	}
	return nil
}

func parseRunCommandOptions(args []string) (runCommandOptions, error) {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	endpoint := flags.String("endpoint", os.Getenv("LLAMA_CATALOG_DIAGNOSTICS_URL"), "private proxy origin")
	backend := flags.String("backend", "", "configured backend ID")
	model := flags.String("model", "", "public model ID already observed ready")
	repetitions := flags.Int("repetitions", 1, "serial repetitions per normal workload (max 3; stress/cache sequence use fixed counts)")
	temperature := flags.Float64("temperature", 0, "requested temperature")
	topP := flags.Float64("top-p", 1, "requested top-p")
	maxOutput := flags.Int(flagMaxOutputTokens, 64, "per-request output cap (max 128)")
	tokenBudget := flags.Int("token-budget", benchmark.MaxTotalTokenBudget, "total reserved output-token budget (max 4096)")
	timeBudget := flags.Duration("time-budget", benchmark.MaxRunDuration, "overall run deadline (max 5m)")
	cacheState := flags.String("cache-state", "unknown", "operator-declared cache state: unknown, warm, or cold")
	allowInterference := flags.Bool("allow-active-inference-interference", false, "required opt-in to generate inference load")
	allowStress := flags.Bool("allow-stress-workload", false, "additional required acknowledgement for repeated stress inference")
	allowUnknownVision := flags.Bool("allow-unknown-vision-capability", false, "explicitly acknowledge the benchmark API cannot verify runtime vision capability")
	streaming := flags.Bool("stream", false, "request bounded SSE streaming and record output timing evidence")
	workloadMode := flags.String("workload-mode", string(benchmark.WorkloadStandard), "workload mode: standard, retrieval, generation, stress, cache-sequence, or vision")
	toolChoice := flags.String("tool-choice", "", "tool_round_trip choice: auto, required, or none (optional)")
	seed := flags.Int64(flagSeed, 0, "deterministic retrieval seed (required in retrieval mode)")
	corpus := flags.String(flagCorpusStyle, "", "retrieval corpus: repetitive, technical, code, or mixed (required in retrieval mode)")
	targetTokens := flags.Int(flagPromptTargetTokens, 0, "approximate retrieval prompt target in tokens (required in retrieval mode)")
	needlePosition := flags.Float64(flagNeedlePosition, -1, "retrieval needle position from 0 to 1 (required in retrieval mode)")
	var workloadSkips workloadSkipFlag
	flags.Var(&workloadSkips, "workload-skip", fmt.Sprintf(
		"standard-mode workload skip: WORKLOAD:REASON:EVIDENCE (repeatable; reason is unsupported_workload or operator_excluded; evidence is required and bounded to %d bytes)",
		benchmark.MaxWorkloadSkipEvidenceBytes,
	))
	if err := flags.Parse(args); err != nil {
		return runCommandOptions{}, err
	}
	if flags.NArg() != 0 {
		return runCommandOptions{}, errors.New("unexpected positional arguments")
	}
	provided := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) { provided[f.Name] = true })
	mode := benchmark.WorkloadMode(*workloadMode)
	validation := runCommandValidation{
		mode: mode, provided: provided, toolChoice: *toolChoice, allowStress: *allowStress,
		allowUnknownVision: *allowUnknownVision, maxOutput: *maxOutput,
		allowInterference: *allowInterference, skips: workloadSkips.skips,
	}
	choice, err := validateRunCommandMode(validation)
	if err != nil {
		return runCommandOptions{}, err
	}
	if err := validatePositiveLimits(*repetitions, *maxOutput, *tokenBudget, *timeBudget); err != nil {
		return runCommandOptions{}, err
	}
	cache, err := validateCacheState(*cacheState)
	if err != nil {
		return runCommandOptions{}, err
	}
	if *endpoint == "" {
		return runCommandOptions{}, errors.New("set --endpoint or LLAMA_CATALOG_DIAGNOSTICS_URL")
	}
	options := runCommandOptions{
		endpoint: *endpoint, backend: *backend, model: *model,
		repetitions: *repetitions, temperature: *temperature, topP: *topP,
		maxOutput: *maxOutput, tokenBudget: *tokenBudget, timeBudget: *timeBudget,
		cacheState: cache, allowInterference: *allowInterference, allowStress: *allowStress,
		allowUnknownVision: *allowUnknownVision, workloadMode: mode,
		toolChoice:    choice,
		streaming:     *streaming,
		workloadSkips: workloadSkips.skips,
	}
	if mode == benchmark.WorkloadStress {
		options.repetitions = benchmark.StressRepetitions
	} else if mode == benchmark.WorkloadCacheSequence {
		options.repetitions = benchmark.CacheSequenceRepetitions
	}
	normalizeVisionOptions(&options, mode, provided)
	if mode == benchmark.WorkloadRetrieval {
		options.retrieval = &benchmark.RetrievalOptions{
			Seed: *seed, Corpus: *corpus, TargetTokens: *targetTokens,
			Position: *needlePosition, MaxRequestBytes: benchmark.MaxRetrievalRequestBytes,
		}
	}
	return options, nil
}

type runCommandValidation struct {
	mode               benchmark.WorkloadMode
	provided           map[string]bool
	toolChoice         string
	allowStress        bool
	allowUnknownVision bool
	maxOutput          int
	allowInterference  bool
	skips              []benchmark.WorkloadSkip
}

func validateRunCommandMode(validation runCommandValidation) (benchmark.ToolChoiceMode, error) {
	if validation.toolChoice != "" && validation.mode != benchmark.WorkloadStandard {
		return "", errors.New("--tool-choice is only supported in standard workload mode")
	}
	choice := benchmark.ToolChoiceMode(validation.toolChoice)
	if !choice.Valid() {
		return "", errors.New("--tool-choice must be auto, required, or none")
	}
	if err := validateWorkloadMode(validation.mode, validation.provided, &validation.allowStress, &validation.allowUnknownVision); err != nil {
		return "", err
	}
	if validation.mode == benchmark.WorkloadVision && validation.provided[flagMaxOutputTokens] &&
		validation.maxOutput > benchmark.MaxVisionOutputTokens {
		return "", errors.New("vision output limit must not exceed 32 tokens")
	}
	if validation.mode != benchmark.WorkloadVision && validation.allowUnknownVision {
		return "", errors.New("--allow-unknown-vision-capability requires --workload-mode=vision")
	}
	if len(validation.skips) > 0 && validation.mode != benchmark.WorkloadStandard {
		return "", errors.New("workload skips are only valid in standard mode")
	}
	if !validation.allowInterference {
		return "", errors.New("live benchmark requires --allow-active-inference-interference")
	}
	return choice, nil
}

func normalizeVisionOptions(options *runCommandOptions, mode benchmark.WorkloadMode, provided map[string]bool) {
	if mode != benchmark.WorkloadVision {
		return
	}
	options.repetitions = 1
	if !provided[flagMaxOutputTokens] {
		options.maxOutput = benchmark.MaxVisionOutputTokens
	}
}

func runCommandWithDir(args []string, directory string) error {
	parsed, err := parseRunCommandOptions(args)
	if err != nil {
		return err
	}
	key := os.Getenv("LLAMA_CATALOG_DIAGNOSTICS_API_KEY")
	client, err := benchmark.NewAPIClient(parsed.endpoint, key)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	record, err := benchmark.Run(ctx, benchmark.RunOptions{
		Client:                       client,
		Backend:                      parsed.backend,
		Model:                        parsed.model,
		Temperature:                  parsed.temperature,
		TopP:                         parsed.topP,
		MaxOutput:                    parsed.maxOutput,
		Repetitions:                  parsed.repetitions,
		CacheState:                   parsed.cacheState,
		TimeBudget:                   parsed.timeBudget,
		TokenBudget:                  parsed.tokenBudget,
		AllowInterference:            parsed.allowInterference,
		AllowStressWorkload:          parsed.allowStress,
		AllowUnknownVisionCapability: parsed.allowUnknownVision,
		Streaming:                    parsed.streaming,
		WorkloadMode:                 parsed.workloadMode,
		ToolChoice:                   parsed.toolChoice,
		Retrieval:                    parsed.retrieval,
		WorkloadSkips:                parsed.workloadSkips,
	})
	if err != nil {
		return err
	}
	path, err := benchmark.WriteRun(directory, record)
	if err != nil {
		return err
	}
	fmt.Printf("run %s (%s) saved to %s\n", record.RunID, record.Status, path)
	if record.Status == benchmark.RunCanceled {
		return errors.New("benchmark canceled; partial report saved")
	}
	return nil
}

func compareCommand(args []string) error {
	flags := flag.NewFlagSet("compare", flag.ContinueOnError)
	baselineID := flags.String("baseline", "", "baseline run ID")
	candidateID := flags.String("candidate", "", "candidate run ID")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *baselineID == "" || *candidateID == "" {
		return errors.New("compare requires --baseline and --candidate run IDs")
	}
	directory, err := reportDirectory()
	if err != nil {
		return err
	}
	return compareCommandWithDir(directory, *baselineID, *candidateID)
}

// compareCommandWithDir is the body of compareCommand extracted so it can be
// exercised against an arbitrary directory (typically a temporary one)
// without depending on the process working directory or the repository layout.
func compareCommandWithDir(directory, baselineID, candidateID string) error {
	baseline, err := benchmark.ReadRun(directory, baselineID)
	if err != nil {
		return err
	}
	candidate, err := benchmark.ReadRun(directory, candidateID)
	if err != nil {
		return err
	}
	report, err := benchmark.Compare(baseline, candidate)
	if err != nil {
		return err
	}
	path, err := benchmark.WriteComparison(directory, report)
	if err != nil {
		return err
	}
	fmt.Printf("comparison saved to %s\n", path)
	return nil
}

func reportDirectory() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", errors.New("could not determine the working directory")
	}
	return reportDirectoryFrom(dir)
}

// reportDirectoryFrom walks up from startDir to locate the repository root
// (marked by a .git directory) and returns the benchmark report directory.
// It is extracted from reportDirectory so the repository-discovery behavior
// can be exercised against temporary directories without changing the working
// directory or mutating the repository.
func reportDirectoryFrom(startDir string) (string, error) {
	for {
		gitPath := filepath.Join(startDir, ".git")
		if _, err := os.Stat(gitPath); err == nil {
			ignoreFile, err := os.ReadFile(filepath.Join(startDir, ".gitignore"))
			if err != nil || !containsIgnoreRule(string(ignoreFile), benchmark.DefaultOutputDir+"/") {
				return "", errors.New("repository .gitignore must exclude benchmark-runs/")
			}
			return filepath.Join(startDir, benchmark.DefaultOutputDir), nil
		}
		parent := filepath.Dir(startDir)
		if parent == startDir {
			return "", errors.New("could not locate the repository root")
		}
		startDir = parent
	}
}

func containsIgnoreRule(contents, rule string) bool {
	for _, line := range strings.Split(contents, "\n") {
		if strings.TrimSpace(line) == rule {
			return true
		}
	}
	return false
}
