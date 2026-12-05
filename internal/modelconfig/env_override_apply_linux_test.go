//go:build linux

package modelconfig

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// envOverrideApplyError is the fixed, value-free rejection text produced by
// checkModelEnvOverrides. The apply-path tests assert it verbatim so the error
// can never grow to carry the env value or name.
const envOverrideApplyError = "requested setting is overridden by a per-model environment variable"

// envOverrideApplyFixture builds the target config for the apply-path tests: a
// model command plus the exact per-model env override that must reject a
// matching typed-setting edit. The override value is synthetic; the test also
// asserts it never appears in any error or result.
func envOverrideApplyFixture(t *testing.T) (targetDir, backupDir string, source []byte) {
	t.Helper()
	targetDir, backupDir = t.TempDir(), t.TempDir()
	if err := os.Chmod(backupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	source = []byte("models: {m: {env: ['LLAMA_ARG_CTX_SIZE=secret-override'], cmd: 'llama-server -c 1024'}}\n")
	if err := os.WriteFile(filepath.Join(targetDir, "config.yaml"), source, 0o640); err != nil {
		t.Fatal(err)
	}
	return targetDir, backupDir, source
}

// envOverrideApplyProposal assembles a self-consistent stored proposal by hand:
// PreviewDocument refuses to create one for the env-overridden fixture, so the
// changes are derived from a real rewrite of the model command and the exact
// source revision and target fingerprint are bound through the existing APIs.
func envOverrideApplyProposal(t *testing.T, targetDir string, source []byte) Proposal {
	t.Helper()
	size := int32(4096)
	settings := CommandSettings{ContextSize: &size}
	_, changes, err := rewriteCommand("llama-server -c 1024", settings)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Setting != "context" || changes[0].Before != "1024" || changes[0].After != "4096" {
		t.Fatalf("unexpected rewrite changes: %#v", changes)
	}
	fingerprint, err := targetFingerprint(targetDir, "config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		t.Fatal(err)
	}
	return Proposal{
		ID: hex.EncodeToString(id), CreatedAt: time.Now().UTC(),
		TargetID: "local", TargetFingerprint: fingerprint,
		ModelID: "m", Revision: sourceRevision(source),
		Settings: settings, Changes: changes,
		Validation: "yaml_syntax_and_supported_command_only",
	}
}

// assertEnvOverrideApplyFailure verifies the mutation failed closed on the
// env-override control with the fixed generic error and no mutation state.
func assertEnvOverrideApplyFailure(t *testing.T, result mutationResult, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("apply accepted edit shadowed by per-model env override: %+v", result)
	}
	if !strings.Contains(err.Error(), envOverrideApplyError) {
		t.Fatalf("unexpected rejection error: %v", err)
	}
	if strings.Contains(err.Error(), "secret-override") || strings.Contains(err.Error(), "LLAMA_ARG_CTX_SIZE") {
		t.Fatalf("error leaked env value or name: %v", err)
	}
	if result.Written || result.Durable || result.OutcomeUnknown || result.BackupID != "" || result.Revision != "" {
		t.Fatalf("rejected apply reported a mutation: %+v", result)
	}
}

// assertEnvOverrideApplyUnchanged verifies the config bytes and the backup
// store are untouched after a rejected apply.
func assertEnvOverrideApplyUnchanged(t *testing.T, targetDir, backupDir string, source []byte) {
	t.Helper()
	current, err := os.ReadFile(filepath.Join(targetDir, "config.yaml"))
	if err != nil || !bytes.Equal(current, source) {
		t.Fatalf("target changed on rejected apply: %v", err)
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("rejected apply created a backup: %v %v", entries, err)
	}
}

// TestEnvOverrideApplyRejectedBeforeWrite proves the local apply path fails
// closed: prepareBackup re-runs PreviewDocument, so the env-overridden context
// edit is rejected before any backup or target write.
func TestEnvOverrideApplyRejectedBeforeWrite(t *testing.T) {
	targetDir, backupDir, source := envOverrideApplyFixture(t)
	proposal := envOverrideApplyProposal(t, targetDir, source)
	result, err := applyReviewedProposal(targetDir, "config.yaml", "local", backupDir, 1, proposal)
	assertEnvOverrideApplyFailure(t, result, err)
	assertEnvOverrideApplyUnchanged(t, targetDir, backupDir, source)

	// The standalone revalidation entry point rejects the same proposal with
	// the same value-free error while the target is unchanged.
	preview, err := RevalidateProposalTarget(targetDir, "config.yaml", "local", proposal)
	if err == nil {
		t.Fatalf("revalidation accepted env-overridden context edit: %+v", preview)
	}
	if !strings.Contains(err.Error(), envOverrideApplyError) {
		t.Fatalf("unexpected revalidation error: %v", err)
	}
	if strings.Contains(err.Error(), "secret-override") || strings.Contains(err.Error(), "LLAMA_ARG_CTX_SIZE") {
		t.Fatalf("revalidation error leaked env value or name: %v", err)
	}
	assertEnvOverrideApplyUnchanged(t, targetDir, backupDir, source)
}

// TestEnvOverrideApplyStoredProposalRejected proves the full stored-proposal
// apply path (SaveProposal + ApplyStoredProposal) also fails closed on the
// env override, leaving the target and backup store untouched.
func TestEnvOverrideApplyStoredProposalRejected(t *testing.T) {
	targetDir, backupDir, source := envOverrideApplyFixture(t)
	proposalDir := t.TempDir()
	if err := os.Chmod(proposalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	proposal := envOverrideApplyProposal(t, targetDir, source)
	if err := SaveProposal(proposalDir, proposal); err != nil {
		t.Fatalf("valid self-consistent proposal not saved: %v", err)
	}
	result, err := ApplyStoredProposal(proposalDir, proposal.ID, targetDir, "config.yaml", "local", backupDir, 1)
	assertEnvOverrideApplyFailure(t, result, err)
	assertEnvOverrideApplyUnchanged(t, targetDir, backupDir, source)
}
