//go:build linux

package modelconfig

import (
	"strings"
	"testing"
	"time"
)

// TestEnumSettingsValidatorLockstep verifies that the preview, proposal, and
// delegated recovery validators accept and reject the same flash_attn and
// cache type enum values.
func TestEnumSettingsValidatorLockstep(t *testing.T) {
	data := []byte("models: {m: {cmd: 'llama-server --flash-attn on --cache-type-k f32 --cache-type-v f32'}}")
	validFlash := []string{"on", "off", "auto"}
	validCache := []string{"f32", "f16", "bf16", "q8_0", "q4_0", "q4_1", "iq4_nl", "q5_0", "q5_1"}
	for _, value := range validFlash {
		settings := CommandSettings{FlashAttn: &[]string{value}[0]}
		checkEnumLockstep(t, data, settings, "flash_attn "+value)
	}
	for _, value := range validCache {
		v := value
		checkEnumLockstep(t, data, CommandSettings{CacheTypeK: &v}, "cache_type_k "+value)
		v = value
		checkEnumLockstep(t, data, CommandSettings{CacheTypeV: &v}, "cache_type_v "+value)
	}
	for _, value := range []string{"ON", "Off ", "enabled", "", "q4_2", "F16", "4"} {
		v := value
		settings := CommandSettings{FlashAttn: &v}
		if _, err := PreviewDocument("local", "m", data, settings); err == nil {
			t.Fatalf("preview accepted invalid flash_attn %q", value)
		}
		if validRecoverySettings(settings) {
			t.Fatalf("recovery validator accepted invalid flash_attn %q", value)
		}
		settings = CommandSettings{CacheTypeK: &v}
		if validRecoverySettings(settings) {
			t.Fatalf("recovery validator accepted invalid cache_type_k %q", value)
		}
		settings = CommandSettings{CacheTypeV: &v}
		if validRecoverySettings(settings) {
			t.Fatalf("recovery validator accepted invalid cache_type_v %q", value)
		}
		if _, err := PreviewDocument("local", "m", data, settings); err == nil {
			t.Fatalf("preview accepted invalid cache_type_v %q", value)
		}
	}
}

func checkEnumLockstep(t *testing.T, data []byte, settings CommandSettings, label string) {
	t.Helper()
	preview, err := PreviewDocument("local", "m", data, settings)
	if err != nil {
		t.Fatalf("preview rejected %s: %v", label, err)
	}
	proposal, err := NewProposal("/target", "config.yaml", preview, settings)
	if err != nil {
		t.Fatalf("proposal rejected %s: %v", label, err)
	}
	if !validProposal(proposal) {
		t.Fatalf("validProposal rejected %s", label)
	}
	if !validRecoverySettings(proposal.Settings) {
		t.Fatalf("recovery validator rejected %s", label)
	}
}

// TestEnumStoredProposalFailsClosed verifies that a stored proposal with an
// invalid enum value fails closed even when its changes list is consistent.
func TestEnumStoredProposalFailsClosed(t *testing.T) {
	for _, value := range []string{"ON", "q4_2", ""} {
		v := value
		proposal := Proposal{
			ID: "0123456789abcdef0123456789abcdef", CreatedAt: time.Now().UTC(),
			TargetID: "local", TargetFingerprint: strings.Repeat("a", 64), ModelID: "m",
			Revision: strings.Repeat("a", 64), Settings: CommandSettings{CacheTypeK: &v},
			Changes:    []SettingChange{{Setting: "cache_type_k", Before: "f32", After: value}},
			Validation: "yaml_syntax_and_supported_command_only",
		}
		if validProposal(proposal) {
			t.Fatalf("validProposal accepted invalid cache type %q", value)
		}
		proposal.Settings = CommandSettings{FlashAttn: &v}
		proposal.Changes = []SettingChange{{Setting: "flash_attn", Before: "on", After: value}}
		if validProposal(proposal) {
			t.Fatalf("validProposal accepted invalid flash_attn %q", value)
		}
	}
}
