package benchmark

import (
	"bytes"
	"context"
	"encoding/csv"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWriteBenchmarkCSVHasStableColumnsAndEscapesValues(t *testing.T) {
	record := csvTestRun(t)
	record.Requested.Backend = `backend,"quoted`
	record.ModelBefore.Identity.BackendID = record.Requested.Backend
	record.ModelAfter.Identity.BackendID = record.Requested.Backend
	data, err := WriteBenchmarkCSV([]RunRecord{record})
	if err != nil {
		t.Fatal(err)
	}
	reader := csv.NewReader(bytes.NewReader(data))
	header, err := reader.Read()
	if err != nil {
		t.Fatal(err)
	}
	if !equalStrings(header, benchmarkCSVHeader) {
		t.Fatalf("CSV header = %v", header)
	}
	rows, err := reader.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("CSV has no data rows")
	}
	foundEscaped := false
	for _, row := range rows {
		if len(row) != len(header) {
			t.Fatalf("CSV row has %d columns, header has %d", len(row), len(header))
		}
		if row[3] == record.Requested.Backend {
			foundEscaped = true
		}
	}
	if !foundEscaped {
		t.Fatalf("quoted backend value was not round-tripped")
	}
	if strings.Contains(string(data), "Return exactly") || strings.Contains(string(data), "TOOL_ROUND_TRIP_OK") {
		t.Fatal("CSV export included prompt or response text")
	}
}

func TestWriteBenchmarkCSVOmitsUnavailableMetrics(t *testing.T) {
	record := csvTestRun(t)
	data, err := WriteBenchmarkCSV([]RunRecord{record})
	if err != nil {
		t.Fatal(err)
	}
	reader := csv.NewReader(bytes.NewReader(data))
	_, _ = reader.Read()
	rows, err := reader.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row[25] != "" || row[26] != "" || row[27] != "" ||
			row[28] != "" || row[29] != "" || row[30] != "" ||
			row[31] != "" || row[32] != "" || row[33] != "" || row[34] != "" {
			t.Fatalf("non-streaming report invented streaming values: %v", row)
		}
	}
}

func TestWriteBenchmarkCSVBoundsSelectionAndOutput(t *testing.T) {
	record := csvTestRun(t)
	variants := make([]RunRecord, MaxCSVRunIDs+1)
	for i := range variants {
		variants[i] = record
		variants[i].RunID = strings.Repeat("0", 31) + string(rune('1'+i))
	}
	if _, err := WriteBenchmarkCSV(variants); err == nil {
		t.Fatal("CSV export accepted more than MaxCSVRunIDs")
	}
	buffer := &boundedCSVBuffer{limit: 3}
	if _, err := buffer.Write([]byte("four")); err == nil {
		t.Fatal("bounded CSV buffer accepted output over its byte limit")
	}
}

func TestWriteBenchmarkCSVRejectsInvalidReports(t *testing.T) {
	record := csvTestRun(t)
	record.Requested.Model = "not-the-observed-model"
	if _, err := WriteBenchmarkCSV([]RunRecord{record}); err == nil {
		t.Fatal("CSV export accepted an invalid report")
	}
}

func csvTestRun(t *testing.T) RunRecord {
	t.Helper()
	server := httptest.NewServer(fakeProxyHandler(t, false))
	t.Cleanup(server.Close)
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0
	record, err := Run(context.Background(), testRunOptions(client))
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
