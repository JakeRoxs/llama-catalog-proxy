package benchmark

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"strconv"
	"time"
)

const (
	MaxCSVRunIDs = 20
	MaxCSVRows   = 500
	MaxCSVBytes  = 1 << 20
)

var benchmarkCSVHeader = []string{
	"export_schema_version", "run_id", "run_status", "backend", "model", "run_started_at",
	"workload_name", "workload_category", "workload_version", "selection", "skip_reason",
	"iteration", "sample_status", "correctness", "request_index", "request_started_at",
	"request_ended_at", "http_status", "request_bytes", "prompt_bytes", "response_bytes",
	"output_bytes", "max_output_tokens", "error_class", "diagnostic_state",
	"response_start_ms", "first_output_ms", "first_reasoning_ms", "first_answer_ms",
	"stream_end_ms", "finish_reason", "stream_prompt_tokens", "stream_completion_tokens",
	"draft_tokens", "draft_tokens_accepted", "proxy_upstream_header_ms", "proxy_first_byte_ms", "proxy_first_output_ms",
	"proxy_first_answer_ms", "proxy_total_duration_ms", "proxy_prompt_tokens",
	"proxy_completion_tokens", "proxy_total_tokens", "proxy_cached_tokens", "proxy_reasoning_tokens",
	"proxy_prompt_ms", "proxy_predicted_ms", "proxy_prompt_n", "proxy_predicted_n",
	"transport_outcome", "generation_outcome", "inspection_state", "proxy_finish_reason",
}

// WriteBenchmarkCSV flattens explicitly selected, validated run reports into a
// stable, privacy-conscious CSV schema. It never includes prompt, response,
// reasoning, skip evidence, secrets, or arbitrary configuration values.
func WriteBenchmarkCSV(records []RunRecord) ([]byte, error) {
	if err := validateBenchmarkCSVSelection(records); err != nil {
		return nil, err
	}
	buffer := &boundedCSVBuffer{limit: MaxCSVBytes}
	writer := csv.NewWriter(buffer)
	if err := writeBenchmarkCSVRows(writer, records); err != nil {
		return nil, err
	}
	writer.Flush()
	if err := writer.Error(); err != nil || buffer.Len() > MaxCSVBytes {
		return nil, csvExportLimitError()
	}
	return append([]byte(nil), buffer.Bytes()...), nil
}

// validateBenchmarkCSVSelection rejects unbounded, invalid, or duplicate run
// selections before any row is written.
func validateBenchmarkCSVSelection(records []RunRecord) error {
	if len(records) == 0 || len(records) > MaxCSVRunIDs {
		return errors.New("CSV export requires a bounded selection of benchmark runs")
	}
	seen := make(map[string]bool, len(records))
	rows := 1
	for _, record := range records {
		if err := record.Validate(); err != nil || seen[record.RunID] {
			return errors.New("CSV export contains an invalid or duplicate benchmark run")
		}
		seen[record.RunID] = true
		rows += benchmarkCSVRowCount(record)
		if rows > MaxCSVRows {
			return errors.New("CSV export exceeds the row limit")
		}
	}
	return nil
}

// writeBenchmarkCSVRows writes the header and every flattened row for the
// selected records.
func writeBenchmarkCSVRows(writer *csv.Writer, records []RunRecord) error {
	if err := writer.Write(benchmarkCSVHeader); err != nil {
		return csvExportLimitError()
	}
	for _, record := range records {
		for _, workload := range record.Workloads {
			selection, skipReason := csvWorkloadSelection(workload)
			if err := writeWorkloadCSVRows(writer, record, workload, selection, skipReason); err != nil {
				return err
			}
		}
	}
	return nil
}

// csvWorkloadSelection derives the selection and skip-reason columns for a
// workload result.
func csvWorkloadSelection(workload WorkloadResult) (selection, skipReason string) {
	selection = "effective"
	if workload.Skipped != nil {
		selection = "skipped"
		skipReason = string(workload.Skipped.Reason)
	}
	return selection, skipReason
}

// writeWorkloadCSVRows flattens one workload's samples and requests into CSV
// rows. A workload with no samples emits one row; a sample with no requests
// emits one row; otherwise each request emits one row.
func writeWorkloadCSVRows(writer *csv.Writer, record RunRecord, workload WorkloadResult, selection, skipReason string) error {
	if len(workload.Samples) == 0 {
		return writeCheckedCSVRow(writer, benchmarkCSVRow(record, workload, selection, skipReason, nil, nil, 0))
	}
	for _, sample := range workload.Samples {
		if len(sample.Requests) == 0 {
			if err := writeCheckedCSVRow(writer, benchmarkCSVRow(record, workload, selection, skipReason, &sample, nil, 0)); err != nil {
				return err
			}
			continue
		}
		for i := range sample.Requests {
			if err := writeCheckedCSVRow(writer, benchmarkCSVRow(record, workload, selection, skipReason, &sample, &sample.Requests[i], i+1)); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeCheckedCSVRow writes one row, mapping the writer's overflow error to
// the export's fixed limit message.
func writeCheckedCSVRow(writer *csv.Writer, row []string) error {
	if err := writer.Write(row); err != nil {
		return csvExportLimitError()
	}
	return nil
}

// csvExportLimitError is the fixed error returned whenever the CSV output
// exceeds a safety limit or the row writer fails.
func csvExportLimitError() error {
	return errors.New("CSV export exceeds the byte limit")
}

func benchmarkCSVRowCount(record RunRecord) int {
	rows := 0
	for _, workload := range record.Workloads {
		if len(workload.Samples) == 0 {
			rows++
			continue
		}
		for _, sample := range workload.Samples {
			if len(sample.Requests) == 0 {
				rows++
			} else {
				rows += len(sample.Requests)
			}
		}
	}
	return rows
}

func benchmarkCSVRow(record RunRecord, workload WorkloadResult, selection, skipReason string, sample *SampleResult, request *RequestMeasurement, requestIndex int) []string {
	row := make([]string, len(benchmarkCSVHeader))
	copy(row, []string{
		strconv.Itoa(SchemaVersion), record.RunID, string(record.Status), record.Requested.Backend,
		record.Requested.Model, record.StartedAt.UTC().Format(time.RFC3339Nano),
		workload.Name, workload.Category, workload.Version, selection, skipReason,
	})
	if sample != nil {
		row[11] = strconv.Itoa(sample.Iteration)
		row[12] = string(sample.Status)
		row[13] = string(sample.Correctness)
		if request == nil {
			return row
		}
		row[14] = strconv.Itoa(requestIndex)
		row[15] = formatCSVTime(request.StartedAt)
		row[16] = formatCSVTime(request.EndedAt)
		row[17] = csvIntIfPositive(request.HTTPStatus)
		row[18] = strconv.Itoa(request.RequestBytes)
		row[19] = strconv.Itoa(request.PromptBytes)
		row[20] = csvIntIfPositive(request.ResponseBytes)
		row[21] = csvIntIfPositive(request.OutputBytes)
		row[22] = strconv.Itoa(request.MaxTokens)
		row[23] = request.ErrorClass
		row[24] = request.DiagnosticState
		row[25] = csvFloat(request.ResponseStartMS)
		row[26] = csvFloat(request.FirstOutputMS)
		row[27] = csvFloat(request.FirstReasoningMS)
		row[28] = csvFloat(request.FirstAnswerMS)
		row[29] = csvFloat(request.StreamEndMS)
		row[30] = request.FinishReason
		row[31] = csvIntPointer(request.StreamPromptTokens)
		row[32] = csvIntPointer(request.StreamCompletionTokens)
		row[33] = csvIntPointer(request.DraftTokens)
		row[34] = csvIntPointer(request.DraftAccepted)
		if observation := request.ProxyObservation; observation != nil {
			row[35] = csvFloat(observation.UpstreamHeaderMs)
			row[36] = csvFloat(observation.FirstByteMs)
			row[37] = csvFloat(observation.FirstOutputMs)
			row[38] = csvFloat(observation.FirstAnswerMs)
			row[39] = csvFloat(observation.TotalDurationMs)
			row[40] = csvInt64Pointer(observation.PromptTokens)
			row[41] = csvInt64Pointer(observation.CompletionTokens)
			row[42] = csvInt64Pointer(observation.TotalTokens)
			row[43] = csvInt64Pointer(observation.CachedTokens)
			row[44] = csvInt64Pointer(observation.ReasoningTokens)
			row[45] = csvFloat(observation.PromptMS)
			row[46] = csvFloat(observation.PredictedMS)
			row[47] = csvInt64Pointer(observation.PromptN)
			row[48] = csvInt64Pointer(observation.PredictedN)
			row[49] = observation.TransportOutcome
			row[50] = observation.GenerationOutcome
			row[51] = observation.InspectionState
			row[52] = observation.FinishReason
		}
	}
	return row
}

func formatCSVTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}

func csvFloat(value *float64) string {
	if value == nil {
		return ""
	}
	return strconv.FormatFloat(*value, 'f', 3, 64)
}

func csvIntPointer(value *int) string {
	if value == nil {
		return ""
	}
	return strconv.Itoa(*value)
}

func csvInt64Pointer(value *int64) string {
	if value == nil {
		return ""
	}
	return strconv.FormatInt(*value, 10)
}

func csvIntIfPositive(value int) string {
	if value <= 0 {
		return ""
	}
	return strconv.Itoa(value)
}

type boundedCSVBuffer struct {
	bytes.Buffer
	limit int
}

func (b *boundedCSVBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.Len() {
		return 0, fmt.Errorf("CSV output exceeds %d bytes", b.limit)
	}
	return b.Buffer.Write(p)
}
