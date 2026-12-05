package proxy

import (
	"strings"
	"testing"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/modelconfig"
)

func TestValidDelegatedSettingChangesAllowsBatchSettings(t *testing.T) {
	changes := []modelconfig.SettingChange{
		{Setting: "batch", Before: "512", After: "1024"},
		{Setting: "ubatch", Before: "128", After: "256"},
	}
	if !validDelegatedSettingChanges(changes) {
		t.Fatal("batch and ubatch should be accepted by delegated preview validation")
	}
}

func TestValidDelegatedSettingChangesRetainsAllowlistAndCountBounds(t *testing.T) {
	allowed := []modelconfig.SettingChange{
		{Setting: "context", Before: "4096", After: "8192"},
		{Setting: "fit", Before: "off", After: "on"},
		{Setting: "fit_context", Before: "4096", After: "8192"},
		{Setting: "fit_target", Before: "120", After: "128"},
		{Setting: "cache_ram", Before: "0", After: "1024"},
		{Setting: "batch", Before: "512", After: "1024"},
		{Setting: "ubatch", Before: "128", After: "256"},
		{Setting: "parallel", Before: "1", After: "2"},
		{Setting: "flash_attn", Before: "off", After: "on"},
		{Setting: "cache_type_k", Before: "f16", After: "q8_0"},
		{Setting: "cache_type_v", Before: "f16", After: "q8_0"},
		{Setting: "gpu_layers", Before: "auto", After: "all"},
	}
	if !validDelegatedSettingChanges(allowed) {
		t.Fatal("all currently supported delegated setting changes should be accepted")
	}
	tooMany := append(append([]modelconfig.SettingChange(nil), allowed...), modelconfig.SettingChange{
		Setting: "context", Before: "8192", After: "16384",
	})
	if validDelegatedSettingChanges(tooMany) {
		t.Fatal("more than twelve delegated changes should be rejected")
	}
	unsupported := []modelconfig.SettingChange{{Setting: "env", Before: "old", After: "new"}}
	if validDelegatedSettingChanges(unsupported) {
		t.Fatal("unsupported setting should be rejected")
	}
	duplicate := []modelconfig.SettingChange{
		{Setting: "context", Before: "4096", After: "8192"},
		{Setting: "context", Before: "8192", After: "16384"},
	}
	if validDelegatedSettingChanges(duplicate) {
		t.Fatal("duplicate setting names should be rejected")
	}
	duplicateSameValue := []modelconfig.SettingChange{
		{Setting: "fit", Before: "off", After: "on"},
		{Setting: "fit", Before: "off", After: "on"},
	}
	if validDelegatedSettingChanges(duplicateSameValue) {
		t.Fatal("repeated setting names should be rejected even with identical values")
	}
}

func TestValidDelegatedSettingChangesValueLengthBounds(t *testing.T) {
	maxValue := strings.Repeat("a", 256)
	atLimit := []modelconfig.SettingChange{
		{Setting: "context", Before: maxValue, After: maxValue},
	}
	if !validDelegatedSettingChanges(atLimit) {
		t.Fatal("exactly 256-byte setting values should be accepted")
	}
	overLimit := []modelconfig.SettingChange{
		{Setting: "context", Before: maxValue + "b", After: "4096"},
	}
	if validDelegatedSettingChanges(overLimit) {
		t.Fatal("257-byte Before value should be rejected")
	}
	overLimitAfter := []modelconfig.SettingChange{
		{Setting: "context", Before: "4096", After: strings.Repeat("a", 257)},
	}
	if validDelegatedSettingChanges(overLimitAfter) {
		t.Fatal("257-byte After value should be rejected")
	}
}
