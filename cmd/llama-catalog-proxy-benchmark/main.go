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

	"github.com/JakeRoxs/llama-catalog-proxy/internal/benchmark"
)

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
	endpoint          string
	backend           string
	model             string
	repetitions       int
	temperature       float64
	topP              float64
	maxOutput         int
	tokenBudget       int
	timeBudget        time.Duration
	cacheState        benchmark.CacheState
	allowInterference bool
	allowStress       bool
	workloadMode      benchmark.WorkloadMode
	retrieval         *benchmark.RetrievalOptions
}

func parseRunCommandOptions(args []string) (runCommandOptions, error) {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	endpoint := flags.String("endpoint", os.Getenv("LLAMA_CATALOG_DIAGNOSTICS_URL"), "private proxy origin")
	backend := flags.String("backend", "", "configured backend ID")
	model := flags.String("model", "", "public model ID already observed ready")
	repetitions := flags.Int("repetitions", 1, "serial repetitions per normal workload (max 3; stress/cache sequence use fixed counts)")
	temperature := flags.Float64("temperature", 0, "requested temperature")
	topP := flags.Float64("top-p", 1, "requested top-p")
	maxOutput := flags.Int("max-output-tokens", 64, "per-request output cap (max 128)")
	tokenBudget := flags.Int("token-budget", benchmark.MaxTotalTokenBudget, "total reserved output-token budget (max 4096)")
	timeBudget := flags.Duration("time-budget", benchmark.MaxRunDuration, "overall run deadline (max 5m)")
	cacheState := flags.String("cache-state", "unknown", "operator-declared cache state: unknown, warm, or cold")
	allowInterference := flags.Bool("allow-active-inference-interference", false, "required opt-in to generate inference load")
	allowStress := flags.Bool("allow-stress-workload", false, "additional required acknowledgement for repeated stress inference")
	workloadMode := flags.String("workload-mode", string(benchmark.WorkloadStandard), "workload mode: standard, retrieval, generation, stress, or cache-sequence")
	seed := flags.Int64("seed", 0, "deterministic retrieval seed (required in retrieval mode)")
	corpus := flags.String("corpus-style", "", "retrieval corpus: repetitive, technical, code, or mixed (required in retrieval mode)")
	targetTokens := flags.Int("prompt-target-tokens", 0, "approximate retrieval prompt target in tokens (required in retrieval mode)")
	needlePosition := flags.Float64("needle-position", -1, "retrieval needle position from 0 to 1 (required in retrieval mode)")
	if err := flags.Parse(args); err != nil {
		return runCommandOptions{}, err
	}
	if flags.NArg() != 0 {
		return runCommandOptions{}, errors.New("unexpected positional arguments")
	}
	provided := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) { provided[f.Name] = true })
	mode := benchmark.WorkloadMode(*workloadMode)
	switch mode {
	case benchmark.WorkloadStandard, benchmark.WorkloadGeneration:
		if provided["seed"] || provided["corpus-style"] || provided["prompt-target-tokens"] || provided["needle-position"] {
			return runCommandOptions{}, errors.New("retrieval settings require --workload-mode=retrieval")
		}
		if *allowStress {
			return runCommandOptions{}, errors.New("--allow-stress-workload requires --workload-mode=stress")
		}
	case benchmark.WorkloadRetrieval:
		if *allowStress {
			return runCommandOptions{}, errors.New("--allow-stress-workload requires --workload-mode=stress")
		}
		for _, name := range []string{"seed", "corpus-style", "prompt-target-tokens", "needle-position"} {
			if !provided[name] {
				return runCommandOptions{}, fmt.Errorf("--%s is required in retrieval mode", name)
			}
		}
	case benchmark.WorkloadStress:
		if !*allowStress {
			return runCommandOptions{}, errors.New("stress workload requires --allow-stress-workload")
		}
		if provided["repetitions"] {
			return runCommandOptions{}, errors.New("stress workload uses a fixed repetition count; do not set --repetitions")
		}
		if provided["seed"] || provided["corpus-style"] || provided["prompt-target-tokens"] || provided["needle-position"] {
			return runCommandOptions{}, errors.New("retrieval settings require --workload-mode=retrieval")
		}
	case benchmark.WorkloadCacheSequence:
		if *allowStress {
			return runCommandOptions{}, errors.New("--allow-stress-workload requires --workload-mode=stress")
		}
		if provided["repetitions"] {
			return runCommandOptions{}, errors.New("cache sequence uses a fixed repetition count; do not set --repetitions")
		}
		if provided["seed"] || provided["corpus-style"] || provided["prompt-target-tokens"] || provided["needle-position"] {
			return runCommandOptions{}, errors.New("retrieval settings require --workload-mode=retrieval")
		}
	default:
		return runCommandOptions{}, errors.New("workload mode must be standard, retrieval, generation, stress, or cache-sequence")
	}
	if !*allowInterference {
		return runCommandOptions{}, errors.New("live benchmark requires --allow-active-inference-interference")
	}
	if *repetitions < 1 || *maxOutput < 1 || *tokenBudget < 1 || *timeBudget <= 0 {
		return runCommandOptions{}, errors.New("repetitions, output-token limit, token budget, and time budget must be positive")
	}
	cache := benchmark.CacheState(*cacheState)
	switch cache {
	case benchmark.CacheUnknown, benchmark.CacheCold, benchmark.CacheWarm:
	default:
		return runCommandOptions{}, errors.New("cache state must be unknown, warm, or cold")
	}
	if *endpoint == "" {
		return runCommandOptions{}, errors.New("set --endpoint or LLAMA_CATALOG_DIAGNOSTICS_URL")
	}
	options := runCommandOptions{
		endpoint: *endpoint, backend: *backend, model: *model,
		repetitions: *repetitions, temperature: *temperature, topP: *topP,
		maxOutput: *maxOutput, tokenBudget: *tokenBudget, timeBudget: *timeBudget,
		cacheState: cache, allowInterference: *allowInterference, allowStress: *allowStress, workloadMode: mode,
	}
	if mode == benchmark.WorkloadStress {
		options.repetitions = benchmark.StressRepetitions
	} else if mode == benchmark.WorkloadCacheSequence {
		options.repetitions = benchmark.CacheSequenceRepetitions
	}
	if mode == benchmark.WorkloadRetrieval {
		options.retrieval = &benchmark.RetrievalOptions{
			Seed: *seed, Corpus: *corpus, TargetTokens: *targetTokens,
			Position: *needlePosition, MaxRequestBytes: benchmark.MaxRetrievalRequestBytes,
		}
	}
	return options, nil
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
		Client:              client,
		Backend:             parsed.backend,
		Model:               parsed.model,
		Temperature:         parsed.temperature,
		TopP:                parsed.topP,
		MaxOutput:           parsed.maxOutput,
		Repetitions:         parsed.repetitions,
		CacheState:          parsed.cacheState,
		TimeBudget:          parsed.timeBudget,
		TokenBudget:         parsed.tokenBudget,
		AllowInterference:   parsed.allowInterference,
		AllowStressWorkload: parsed.allowStress,
		WorkloadMode:        parsed.workloadMode,
		Retrieval:           parsed.retrieval,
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
