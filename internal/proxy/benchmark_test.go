package proxy

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/catalog"
)

// benchmarkTestModels returns a cached catalog snapshot with one canonical
// model row advertising one alias.
func benchmarkTestModels() []catalog.BackendModel {
	return []catalog.BackendModel{{
		BackendID: "local",
		Prefix:    "local/",
		Models: []map[string]any{
			{"id": "m", "meta": map[string]any{"llamaswap": map[string]any{"aliases": []any{"short"}}}},
		},
	}}
}

func TestResolveBenchmarkRequestModel(t *testing.T) {
	tests := []struct {
		name    string
		backend string
		model   string
		want    string
		err     string
	}{
		{name: "canonical public ID", backend: "local", model: "local/m", want: "local/m"},
		{name: "local ID", backend: "local", model: "m", want: "local/m"},
		{name: "advertised alias", backend: "local", model: "short", want: "local/m"},
		{name: "prefixed alias", backend: "local", model: "local/short", want: "local/m"},
		{name: "unknown backend", backend: "other", model: "m", err: "model not found in catalog"},
		{name: "unknown model", backend: "local", model: "nope", err: "model not found in catalog"},
		{name: "empty model", backend: "local", model: "", err: "model not found in catalog"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checkResolveBenchmarkRequestModel(t, test.backend, test.model, test.want, test.err)
		})
	}
}

// checkResolveBenchmarkRequestModel asserts the outcome of one resolution case:
// either the exact expected error with an empty result, or the canonical ID.
func checkResolveBenchmarkRequestModel(t *testing.T, backend, model, want, wantErr string) {
	t.Helper()
	got, err := resolveBenchmarkRequestModel(benchmarkTestModels(), backend, model)
	if wantErr != "" {
		if err == nil || err.Error() != wantErr {
			t.Fatalf("resolveBenchmarkRequestModel(%q, %q) error = %v, want %q", backend, model, err, wantErr)
		}
		if got != "" {
			t.Fatalf("resolveBenchmarkRequestModel returned %q with error", got)
		}
		return
	}
	if err != nil {
		t.Fatalf("resolveBenchmarkRequestModel(%q, %q): %v", backend, model, err)
	}
	if got != want {
		t.Fatalf("resolveBenchmarkRequestModel(%q, %q) = %q, want %q", backend, model, got, want)
	}
}

func TestResolveBenchmarkRequestModelAmbiguous(t *testing.T) {
	// One backend, two canonical rows reachable through one filter (exact
	// local ID of one row plus alias match on another) is ambiguous.
	duplicate := []catalog.BackendModel{{
		BackendID: "local",
		Prefix:    "local/",
		Models: []map[string]any{
			{"id": "m"},
			{"id": "second", "meta": map[string]any{"llamaswap": map[string]any{"aliases": []any{"m"}}}},
		},
	}}
	got, err := resolveBenchmarkRequestModel(duplicate, "local", "m")
	if err == nil || err.Error() != "ambiguous model: multiple catalog matches" {
		t.Fatalf("ambiguity error = %v", err)
	}
	if got != "" {
		t.Fatalf("ambiguous resolve returned %q", got)
	}
}

// TestBenchmarkCatalogProjection verifies the discovery contract: only the
// canonical public ID (prefix plus local ID) of rows with a nonempty local ID
// is exposed; no metadata or aliases leak; never-fetched backends report null
// fetched_at with an empty model list.
func TestBenchmarkCatalogProjection(t *testing.T) {
	fetchedAt := time.Date(2026, 12, 5, 10, 30, 0, 0, time.UTC)
	models := []catalog.BackendModel{
		{
			BackendID: "local",
			Prefix:    "local/",
			FetchedAt: fetchedAt,
			Models: []map[string]any{
				{"id": "m", "meta": map[string]any{"llamaswap": map[string]any{"aliases": []any{"short"}}}},
				// Duplicate llama-swap alias row: its ID must not surface
				// as a selectable canonical model.
				{"id": "short", "meta": map[string]any{"llamaswap": map[string]any{"type": "alias"}}},
				{"id": ""},
				{"no-id": true},
				{"id": 42},
			},
		},
		{BackendID: "cold", Prefix: "cold/"},
	}
	projection := benchmarkCatalogProjection(models)
	if len(projection) != 2 {
		t.Fatalf("projection length = %d, want 2 (all cached backends)", len(projection))
	}
	first := projection[0]
	if first.BackendID != "local" || first.Prefix != "local/" {
		t.Fatalf("backend identity = %q/%q", first.BackendID, first.Prefix)
	}
	if first.FetchedAt == nil || !first.FetchedAt.Equal(fetchedAt) {
		t.Fatalf("fetched_at = %v, want %v", first.FetchedAt, fetchedAt)
	}
	if len(first.Models) != 1 || first.Models[0].PublicID != "local/m" {
		t.Fatalf("models = %+v, want exactly local/m", first.Models)
	}
	second := projection[1]
	if second.FetchedAt != nil {
		t.Fatalf("never-fetched backend reported fetched_at %v", second.FetchedAt)
	}
	if len(second.Models) != 0 {
		t.Fatalf("never-fetched backend models = %+v, want empty", second.Models)
	}
	encoded, err := json.Marshal(projection)
	if err != nil {
		t.Fatal(err)
	}
	body := string(encoded)
	for _, forbidden := range []string{"short", "aliases", "meta", "llamaswap", `"42"`} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("projection leaked %q: %s", forbidden, body)
		}
	}
	if !strings.Contains(body, `"fetched_at":null`) {
		t.Fatalf("projection missing null fetched_at: %s", body)
	}
	if !strings.Contains(body, `"public_id":"local/m"`) {
		t.Fatalf("projection missing public ID: %s", body)
	}
}
