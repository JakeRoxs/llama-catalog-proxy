package benchmark

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type RunSummary struct {
	RunID     string    `json:"run_id"`
	StartedAt time.Time `json:"started_at"`
	Status    RunStatus `json:"status"`
	Backend   string    `json:"backend"`
	Model     string    `json:"model"`
}

var ErrRunNotFound = errors.New("benchmark run not found")

func ListRuns(directory string) ([]RunSummary, bool, error) {
	const maxEntries, maxRuns = 2048, 100
	file, err := os.Open(directory)
	if err != nil {
		return nil, false, errors.New("benchmark report directory could not be opened")
	}
	defer file.Close()
	entries, err := file.ReadDir(maxEntries + 1)
	if err != nil && err != io.EOF {
		return nil, false, errors.New("benchmark report directory could not be listed")
	}
	if len(entries) > maxEntries {
		return nil, false, errors.New("benchmark report directory exceeds the listing limit")
	}
	type candidate struct {
		id      string
		modTime time.Time
	}
	var candidates []candidate
	for _, entry := range entries {
		id := strings.TrimSuffix(entry.Name(), ".json")
		if !strings.HasSuffix(entry.Name(), ".json") || !runIDPattern.MatchString(id) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil, false, errors.New("benchmark report directory contains an invalid run")
		}
		candidates = append(candidates, candidate{id: id, modTime: info.ModTime()})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].modTime.Equal(candidates[j].modTime) {
			return candidates[i].id < candidates[j].id
		}
		return candidates[i].modTime.After(candidates[j].modTime)
	})
	truncated := len(candidates) > maxRuns
	if truncated {
		candidates = candidates[:maxRuns]
	}
	runs := make([]RunSummary, 0, len(candidates))
	for _, candidate := range candidates {
		record, err := ReadRun(directory, candidate.id)
		if err != nil {
			return nil, false, err
		}
		runs = append(runs, RunSummary{
			RunID: record.RunID, StartedAt: record.StartedAt, Status: record.Status,
			Backend: record.Requested.Backend, Model: record.Requested.Model,
		})
	}
	return runs, truncated, nil
}

func WriteRun(directory string, record RunRecord) (string, error) {
	if err := record.Validate(); err != nil {
		return "", fmt.Errorf("invalid benchmark run: %w", err)
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return "", errors.New("could not encode benchmark run")
	}
	if len(data) > MaxReportBytes {
		return "", errors.New("benchmark report exceeds the size limit")
	}
	name := record.RunID + ".json"
	if err := writeNewReport(directory, name, data); err != nil {
		return "", err
	}
	return filepath.Join(directory, name), nil
}

func ReadRun(directory, runID string) (RunRecord, error) {
	if !runIDPattern.MatchString(runID) {
		return RunRecord{}, ErrRunNotFound
	}
	path := filepath.Join(directory, runID+".json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return RunRecord{}, ErrRunNotFound
	}
	if err != nil {
		return RunRecord{}, errors.New("benchmark run report could not be opened")
	}
	if !info.Mode().IsRegular() || info.Size() > MaxReportBytes {
		return RunRecord{}, errors.New("benchmark run report is invalid or too large")
	}
	file, err := os.Open(path)
	if err != nil {
		return RunRecord{}, errors.New("benchmark run report could not be opened")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, MaxReportBytes+1))
	if err != nil || len(data) > MaxReportBytes {
		return RunRecord{}, errors.New("benchmark run report could not be read")
	}
	var record RunRecord
	if err := json.Unmarshal(data, &record); err != nil || record.RunID != runID {
		return RunRecord{}, errors.New("benchmark run report is invalid")
	}
	if err := record.Validate(); err != nil {
		return RunRecord{}, errors.New("benchmark run report failed validation")
	}
	return record, nil
}

func WriteComparison(directory string, report ComparisonReport) (string, error) {
	if report.SchemaVersion != SchemaVersion ||
		!runIDPattern.MatchString(report.BaselineRunID) ||
		!runIDPattern.MatchString(report.CandidateRunID) ||
		!validComparisonWorkloadCount(report) {
		return "", errors.New("invalid benchmark comparison")
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", errors.New("could not encode benchmark comparison")
	}
	if len(data) > MaxReportBytes {
		return "", errors.New("benchmark comparison exceeds the size limit")
	}
	name := "comparison-" + report.BaselineRunID + "-" + report.CandidateRunID + ".json"
	if err := writeNewReport(directory, name, data); err != nil {
		return "", err
	}
	return filepath.Join(directory, name), nil
}

// validComparisonWorkloadCount checks the comparison workload count against
// the workload count of the report's declared mode.
func validComparisonWorkloadCount(report ComparisonReport) bool {
	specs := RequestedConfiguration{WorkloadMode: report.WorkloadMode}.workloadSpecs()
	return specs != nil && len(report.Workloads) == len(specs)
}

// immutableWriteVocabulary carries the caller-specific errors returned at
// each step of the shared immutable atomic-write primitive. Pre-building the
// errors keeps every caller's exact error vocabulary while the primitive
// itself stays generic and free of message construction.
type immutableWriteVocabulary struct {
	tempCreated     error
	permissions     error
	written         error
	synced          error
	closed          error
	committed       error
	tempRemoved     error
	directoryOpened error
	directorySynced error
}

// writeImmutableFile is the shared durable write primitive used by the
// benchmark report writer and the A/B journal store. It commits data as a new
// file named name inside directory: a 0600 temp file is written, fsynced, and
// closed, then hard-linked into place so an existing target is never
// overwritten, the temp file is removed, and the directory is fsynced. Each
// failure returns the caller's pre-built error for that step. The directory
// must already exist with private permissions; directory validation stays
// with the callers.
func writeImmutableFile(directory, pattern, name string, data []byte, vocab immutableWriteVocabulary) error {
	temp, err := os.CreateTemp(directory, pattern)
	if err != nil {
		return vocab.tempCreated
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0600); err != nil {
		_ = temp.Close()
		return vocab.permissions
	}
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return vocab.written
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return vocab.synced
	}
	if err := temp.Close(); err != nil {
		return vocab.closed
	}
	target := filepath.Join(directory, name)
	if err := os.Link(tempName, target); err != nil {
		return vocab.committed
	}
	if err := os.Remove(tempName); err != nil {
		return vocab.tempRemoved
	}
	dir, err := os.Open(directory)
	if err != nil {
		return vocab.directoryOpened
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return vocab.directorySynced
	}
	return nil
}

var reportWriteVocabulary = immutableWriteVocabulary{
	tempCreated:     errors.New("temporary benchmark report could not be created"),
	permissions:     errors.New("benchmark report permissions could not be restricted"),
	written:         errors.New("benchmark report could not be written"),
	synced:          errors.New("benchmark report could not be synchronized"),
	closed:          errors.New("benchmark report could not be closed"),
	committed:       errors.New("benchmark report could not be committed without overwriting an existing file"),
	tempRemoved:     errors.New("temporary benchmark report could not be removed"),
	directoryOpened: errors.New("benchmark report directory could not be opened"),
	directorySynced: errors.New("benchmark report directory could not be synchronized"),
}

func writeNewReport(directory, name string, data []byte) error {
	if filepath.Base(name) != name || name == "." || name == string(filepath.Separator) {
		return errors.New("invalid benchmark report filename")
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return errors.New("benchmark report directory could not be created")
	}
	directoryInfo, err := os.Lstat(directory)
	if err != nil || !directoryInfo.IsDir() || directoryInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("benchmark report directory must be a real directory")
	}
	if err := os.Chmod(directory, 0700); err != nil {
		return errors.New("benchmark report directory permissions could not be restricted")
	}
	return writeImmutableFile(directory, ".benchmark-report-*", name, data, reportWriteVocabulary)
}
