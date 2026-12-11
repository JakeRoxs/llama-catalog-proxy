package catalog

import (
	"encoding/json"
	"testing"
)

func TestModelMetadataOmitsInvalidAndMissingLimits(t *testing.T) {
	row := map[string]any{
		"context_length": json.Number("9223372036854775808"),
		"context_window": json.Number("1.5"),
		"meta": map[string]any{
			"n_ctx": json.Number("4096"),
			"llamaswap": map[string]any{
				"context_length": json.Number("-1"),
				"reasoning":      "true",
				"role":           "private configuration",
			},
		},
	}
	metadata := ModelMetadata(row)
	want := AdvertisedModelMetadata{NCtx: 4096}
	if metadata == nil || *metadata != want {
		t.Fatalf("projected metadata = %+v, want %+v", metadata, want)
	}
}
