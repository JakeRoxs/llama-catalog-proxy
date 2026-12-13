package catalog

import (
	"encoding/json"
	"math"
)

// AdvertisedModelMetadata is the allowlisted catalog metadata shared with peers.
// The limits are independent declarations, not measured runtime settings.
type AdvertisedModelMetadata struct {
	ContextLength int64                   `json:"context_length,omitempty"`
	ContextWindow int64                   `json:"context_window,omitempty"`
	NCtx          int64                   `json:"n_ctx,omitempty"`
	LlamaSwap     *LlamaSwapModelMetadata `json:"llamaswap,omitempty"`
}

type LlamaSwapModelMetadata struct {
	ContextLength int64  `json:"context_length,omitempty"`
	Type          string `json:"type,omitempty"`
	Role          string `json:"role,omitempty"`
	Reasoning     *bool  `json:"reasoning,omitempty"`
	Vision        *bool  `json:"vision,omitempty"`
}

// Valid checks metadata received from a peer. Zero limits represent omission.
func (m AdvertisedModelMetadata) Valid() bool {
	if m.ContextLength < 0 || m.ContextWindow < 0 || m.NCtx < 0 {
		return false
	}
	return m.LlamaSwap == nil || (m.LlamaSwap.ContextLength >= 0 &&
		m.LlamaSwap.Type == modelMetadataType(m.LlamaSwap.Type) &&
		m.LlamaSwap.Role == modelMetadataRole(m.LlamaSwap.Role))
}

// ModelMetadata projects only supported fields from a canonical catalog row.
func ModelMetadata(row map[string]any) *AdvertisedModelMetadata {
	meta, _ := row["meta"].(map[string]any)
	raw, _ := meta["llamaswap"].(map[string]any)
	llamaSwap := LlamaSwapModelMetadata{
		ContextLength: advertisedLimit(raw["context_length"]),
		Type:          modelMetadataType(raw["type"]),
		Role:          modelMetadataRole(raw["role"]),
		Reasoning:     advertisedBool(raw["reasoning"]),
		Vision:        advertisedBool(raw["vision"]),
	}
	metadata := AdvertisedModelMetadata{
		ContextLength: advertisedLimit(row["context_length"]),
		ContextWindow: advertisedLimit(row["context_window"]),
		NCtx:          advertisedLimit(meta["n_ctx"]),
	}
	if llamaSwap != (LlamaSwapModelMetadata{}) {
		metadata.LlamaSwap = &llamaSwap
	}
	if metadata == (AdvertisedModelMetadata{}) {
		return nil
	}
	return &metadata
}

func modelMetadataType(value any) string {
	switch name, _ := value.(string); name {
	case "model", "peer", "selector":
		return name
	}
	return ""
}

func modelMetadataRole(value any) string {
	// Role is custom llama-swap metadata, not a free-form federated field.
	if role, _ := value.(string); role == "chat" {
		return role
	}
	return ""
}

func advertisedBool(value any) *bool {
	if b, ok := value.(bool); ok {
		return &b
	}
	return nil
}

func advertisedLimit(value any) int64 {
	var n int64
	switch value := value.(type) {
	case json.Number:
		var err error
		n, err = value.Int64()
		if err != nil {
			return 0
		}
	case int:
		n = int64(value)
	case int64:
		n = value
	case float64:
		if value > 0 && value < 0x1p63 && math.Trunc(value) == value {
			n = int64(value)
		}
	}
	return max(n, 0)
}
