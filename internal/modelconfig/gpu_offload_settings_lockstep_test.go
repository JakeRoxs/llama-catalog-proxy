//go:build linux

package modelconfig

import (
	"strings"
	"testing"
	"time"
)

// TestGPUOffloadValidatorLockstep verifies that the preview, proposal, and
// delegated recovery validators accept and reject the same GPU offload
// spellings: auto, all, or an integer of at least -1.
func TestGPUOffloadValidatorLockstep(t *testing.T) {
	data := []byte("models: {m: {cmd: 'llama-server -ngl 24'}}")
	for _, value := range []string{"auto", "all", "-1", "0", "1", "24"} {
		v := value
		settings := CommandSettings{GPUOffload: &v}
		preview, err := PreviewDocument("local", "m", data, settings)
		if err != nil {
			t.Fatalf("preview rejected gpu_layers %q: %v", value, err)
		}
		proposal, err := NewProposal("/target", "config.yaml", preview, settings)
		if err != nil {
			t.Fatalf("proposal rejected gpu_layers %q: %v", value, err)
		}
		if !validProposal(proposal) {
			t.Fatalf("validProposal rejected gpu_layers %q", value)
		}
		if !validRecoverySettings(proposal.Settings) {
			t.Fatalf("recovery validator rejected gpu_layers %q", value)
		}
	}
	for _, value := range []string{"-2", "-100", "abc", "AUTO", "All", "", "24x", "99999999999"} {
		v := value
		settings := CommandSettings{GPUOffload: &v}
		if _, err := PreviewDocument("local", "m", data, settings); err == nil {
			t.Fatalf("preview accepted invalid gpu_layers %q", value)
		}
		if validRecoverySettings(settings) {
			t.Fatalf("recovery validator accepted invalid gpu_layers %q", value)
		}
	}
	// A stored proposal with an invalid GPU offload value must fail closed
	// even when its changes list is consistent with the stored settings.
	for _, value := range []string{"-2", "AUTO", ""} {
		v := value
		proposal := Proposal{
			ID: "0123456789abcdef0123456789abcdef", CreatedAt: time.Now().UTC(),
			TargetID: "local", TargetFingerprint: strings.Repeat("a", 64), ModelID: "m",
			Revision: strings.Repeat("a", 64), Settings: CommandSettings{GPUOffload: &v},
			Changes:    []SettingChange{{Setting: "gpu_layers", Before: "24", After: value}},
			Validation: "yaml_syntax_and_supported_command_only",
		}
		if validProposal(proposal) {
			t.Fatalf("validProposal accepted invalid gpu_layers %q", value)
		}
	}
	// The gpu_layers key must map only to GPUOffload: verify the recorder
	// writes exactly that key and rejects invalid spellings.
	requested := make(map[string]string)
	if !addRequestedGPUOffload(requested, strPtr("all")) {
		t.Fatal("addRequestedGPUOffload rejected a valid symbol")
	}
	if len(requested) != 1 {
		t.Fatalf("unexpected extra keys recorded: %#v", requested)
	}
	if _, ok := requested["gpu_layers"]; !ok {
		t.Fatal("gpu_layers key not recorded for a valid symbol")
	}
	if addRequestedGPUOffload(requested, strPtr("-2")) {
		t.Fatal("addRequestedGPUOffload accepted an invalid value")
	}
}
