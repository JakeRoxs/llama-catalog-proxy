//go:build linux

package modelconfig

import "testing"

// TestValidRecoverySettingsPresenceRule pins the presence behavior preserved
// by the complexity refactor: an empty CommandSettings is rejected, and a
// presence-only boolean setting (Fit) counts as specified without any value
// constraint.
func TestValidRecoverySettingsPresenceRule(t *testing.T) {
	if validRecoverySettings(CommandSettings{}) {
		t.Fatal("recovery validator accepted empty settings")
	}
	fit := true
	if !validRecoverySettings(CommandSettings{Fit: &fit}) {
		t.Fatal("recovery validator rejected fit-only settings")
	}
}

// TestValidRecoverySettingsNumericBounds pins each numeric bound the recovery
// validator enforces independently of the batch/parallel/enum lockstep suites.
func TestValidRecoverySettingsNumericBounds(t *testing.T) {
	if !validRecoverySettings(CommandSettings{ContextSize: int32Ptr(0)}) {
		t.Fatal("recovery validator rejected context size 0")
	}
	if validRecoverySettings(CommandSettings{ContextSize: int32Ptr(-1)}) {
		t.Fatal("recovery validator accepted negative context size")
	}
	if !validRecoverySettings(CommandSettings{CacheRAM: int32Ptr(-1)}) {
		t.Fatal("recovery validator rejected cache RAM -1")
	}
	if validRecoverySettings(CommandSettings{CacheRAM: int32Ptr(-2)}) {
		t.Fatal("recovery validator accepted cache RAM -2")
	}
}
