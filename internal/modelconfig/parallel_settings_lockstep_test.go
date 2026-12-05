//go:build linux

package modelconfig

import (
	"strings"
	"testing"
	"time"
)

// TestParallelSettingsValidatorLockstep verifies that the preview, proposal,
// and delegated recovery validators accept and reject the same parallel slot
// counts: -1 (auto) or >=1, rejecting 0 and values below -1.
func TestParallelSettingsValidatorLockstep(t *testing.T) {
	data := []byte("models: {m: {cmd: 'llama-server --parallel 4'}}")
	for _, value := range []int32{-1, 1, 8} {
		settings := CommandSettings{Parallel: &value}
		preview, err := PreviewDocument("local", "m", data, settings)
		if err != nil {
			t.Fatalf("preview rejected parallel %d: %v", value, err)
		}
		proposal, err := NewProposal("/target", "config.yaml", preview, settings)
		if err != nil {
			t.Fatalf("proposal rejected parallel %d: %v", value, err)
		}
		if !validProposal(proposal) {
			t.Fatalf("validProposal rejected parallel %d", value)
		}
		if !validRecoverySettings(proposal.Settings) {
			t.Fatalf("recovery validator rejected parallel %d", value)
		}
	}
	for _, value := range []int32{0, -2, -100} {
		settings := CommandSettings{Parallel: &value}
		if _, err := PreviewDocument("local", "m", data, settings); err == nil {
			t.Fatalf("preview accepted invalid parallel %d", value)
		}
		if validRecoverySettings(settings) {
			t.Fatalf("recovery validator accepted invalid parallel %d", value)
		}
	}
	// A stored proposal with an invalid parallel value must fail closed even
	// when its changes list is consistent with the stored settings.
	value := int32(0)
	settings := CommandSettings{Parallel: &value}
	proposal := Proposal{
		ID: "0123456789abcdef0123456789abcdef", CreatedAt: time.Now().UTC(),
		TargetID: "local", TargetFingerprint: strings.Repeat("a", 64), ModelID: "m",
		Revision: strings.Repeat("a", 64), Settings: settings,
		Changes:    []SettingChange{{Setting: "parallel", Before: "4", After: "0"}},
		Validation: "yaml_syntax_and_supported_command_only",
	}
	if validProposal(proposal) {
		t.Fatal("validProposal accepted invalid parallel value")
	}
	// A batch-only proposal must not be extended by a stray parallel change.
	batch := int32(512)
	mixed := Proposal{
		ID: "0123456789abcdef0123456789abcdef", CreatedAt: time.Now().UTC(),
		TargetID: "local", TargetFingerprint: strings.Repeat("a", 64), ModelID: "m",
		Revision: strings.Repeat("a", 64), Settings: CommandSettings{Batch: &batch},
		Changes:    []SettingChange{{Setting: "batch", Before: "1024", After: "512"}},
		Validation: "yaml_syntax_and_supported_command_only",
	}
	if !validProposal(mixed) {
		t.Fatal("validProposal rejected a valid batch-only proposal")
	}
}
