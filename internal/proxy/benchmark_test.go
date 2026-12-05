package proxy

import (
	"testing"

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
