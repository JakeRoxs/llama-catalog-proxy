//go:build linux

package modelconfig

import (
	"strings"
	"testing"
	"time"
)

// TestBatchSettingsValidatorLockstep verifies that the proposal validator and
// the delegated recovery validator accept and reject the same batch values,
// matching the preview path's 1..4096 catalog policy range.
func TestBatchSettingsValidatorLockstep(t *testing.T) {
	data := []byte("models: {m: {cmd: 'llama-server -b 1024'}}")
	for _, value := range []int32{1, 512, 4096} {
		settings := CommandSettings{Batch: &value}
		preview, err := PreviewDocument("local", "m", data, settings)
		if err != nil {
			t.Fatalf("preview rejected batch %d: %v", value, err)
		}
		proposal, err := NewProposal("/target", "config.yaml", preview, settings)
		if err != nil {
			t.Fatalf("proposal rejected batch %d: %v", value, err)
		}
		if !validProposal(proposal) {
			t.Fatalf("validProposal rejected batch %d", value)
		}
		if !validRecoverySettings(proposal.Settings) {
			t.Fatalf("recovery validator rejected batch %d", value)
		}
	}
	for _, value := range []int32{0, -1, 4097} {
		settings := CommandSettings{Batch: &value}
		if _, err := PreviewDocument("local", "m", data, settings); err == nil {
			t.Fatalf("preview accepted out-of-range batch %d", value)
		}
		if validRecoverySettings(settings) {
			t.Fatalf("recovery validator accepted out-of-range batch %d", value)
		}
	}
	// An out-of-range value embedded in a stored proposal must fail closed
	// even when the changes list is consistent with the stored settings.
	value := int32(5000)
	settings := CommandSettings{Batch: &value}
	proposal := Proposal{
		ID: "0123456789abcdef0123456789abcdef", CreatedAt: time.Now().UTC(),
		TargetID: "local", TargetFingerprint: strings.Repeat("a", 64), ModelID: "m",
		Revision: strings.Repeat("a", 64), Settings: settings,
		Changes:    []SettingChange{{Setting: "batch", Before: "1024", After: "5000"}},
		Validation: "yaml_syntax_and_supported_command_only",
	}
	if validProposal(proposal) {
		t.Fatal("validProposal accepted out-of-range batch value")
	}
}
