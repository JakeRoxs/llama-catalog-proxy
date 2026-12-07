package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/auditlog"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/federation"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modelconfig"
)

func peerCLIConfig(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	store := filepath.Join(root, "federation")
	audit := filepath.Join(root, "audit")
	for _, directory := range []string{store, audit} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	contents := fmt.Sprintf(`
default_backend: local
backends:
  local:
    url: http://127.0.0.1:9292
peer:
  node_id: node-a
  listen: 127.0.0.1:9293
  tls_cert_file: %q
  tls_key_file: %q
  federation_id: lab.example
  client_ca_file: %q
  client_crl_file: %q
  crl_max_age: 24h
  membership_directory: %q
  audit_directory: %q
  peers: {}
`, filepath.Join(root, "node.pem"), filepath.Join(root, "node.key"), filepath.Join(root, "ca.pem"), filepath.Join(root, "ca.crl.pem"), store, audit)
	configPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(configPath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath, store
}

func TestPeerCLIInvitationAndMembershipCommandsSharePersistentStore(t *testing.T) {
	configPath, serverStore := setupPeerCLIStore(t)
	defer serverStore.Close()

	invitation := createAndVerifyInvitation(t, configPath)
	consumeInvitation(t, serverStore, invitation.Code)
	assertMembersListAndAudit(t, configPath, invitation)
}

func setupPeerCLIStore(t *testing.T) (string, *federation.PairingStore) {
	t.Helper()
	configPath, storeDirectory := peerCLIConfig(t)
	store, err := federation.OpenPairingStore(storeDirectory, "lab.example", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	return configPath, store
}

func createAndVerifyInvitation(t *testing.T, configPath string) federation.Invitation {
	t.Helper()
	var created bytes.Buffer
	if err := runPeerCommand([]string{"invite", "create", "--config", configPath, "--node-id", "node-b"}, &created, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var invitation federation.Invitation
	if err := json.Unmarshal(created.Bytes(), &invitation); err != nil || invitation.Code == "" {
		t.Fatalf("CLI invitation output = %q, %v", created.String(), err)
	}
	var listed bytes.Buffer
	if err := runPeerCommand([]string{"invite", "list", "--config", configPath}, &listed, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(listed.String(), invitation.Code) || !strings.Contains(listed.String(), "node-b") {
		t.Fatalf("CLI list exposed a code or omitted the expected node: %s", listed.String())
	}
	return invitation
}

func consumeInvitation(t *testing.T, store *federation.PairingStore, code string) {
	t.Helper()
	if _, err := store.ConsumeInvitation(code, "node-b", strings.Repeat("a", 64), time.Now()); err != nil {
		t.Fatal(err)
	}
}

func assertMembersListAndAudit(t *testing.T, configPath string, invitation federation.Invitation) {
	t.Helper()
	var members bytes.Buffer
	if err := runPeerCommand([]string{"members", "list", "--config", configPath}, &members, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(members.String(), "node-b") {
		t.Fatalf("CLI did not observe server membership: %s", members.String())
	}
	audit, err := auditlog.Open(filepath.Join(filepath.Dir(configPath), "audit"), "node-a")
	if err != nil {
		t.Fatal(err)
	}
	defer audit.Close()
	events, err := audit.ListRecent(20)
	if err != nil {
		t.Fatal(err)
	}
	auditBytes, _ := json.Marshal(events)
	foundCLI := false
	for _, event := range events {
		if event.Action == "pairing.invitation.create" && event.PrincipalType == "local_cli" && event.LocalAccount != "" {
			foundCLI = true
		}
	}
	if !foundCLI || strings.Contains(string(auditBytes), invitation.Code) {
		t.Fatalf("CLI operator attribution missing or invitation code leaked into audit: %+v", events)
	}
}

func TestPeerCLIRequiresProtectedInvitationFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invite-code")
	if err := os.WriteFile(path, []byte("opaque-code\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readPeerInvitation(path); err == nil {
		t.Fatal("group-readable invitation file accepted")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, err := readPeerInvitation(path); err != nil || code != "opaque-code" {
		t.Fatalf("protected invitation file = %q, %v", code, err)
	}
	if err := os.WriteFile(path, []byte(`{"code":"json-one-time-code","node_id":"node-b","expires_at":"2026-11-16T00:10:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, err := readPeerInvitation(path); err != nil || code != "json-one-time-code" {
		t.Fatalf("protected invitation JSON file = %q, %v", code, err)
	}
}

func TestPeerCLIGrantsRespectStaticCeilingAndPersistOwnerGrant(t *testing.T) {
	root := t.TempDir()
	configPath, paths, store := setupPeerCLIEnvironment(t, root)
	defer store.Close()

	grant := createOwnerGrantViaCLI(t, configPath, paths)
	verifyGrantListed(t, configPath, grant)
	revokeOwnerGrantViaCLI(t, configPath, paths, grant)
	verifyGrantAudit(t, paths, grant)
}

// TestPeerCLIGrantAllModelsUntilRevoked covers the CLI all-model wildcard and
// until-revoked opt-in: --models * creates an all-model grant that authorizes
// any model on its tuple, --until-revoked persists a zero expiry that never
// lapses, and combining --until-revoked with an explicit --expires-in is
// rejected at parse time.
func TestPeerCLIGrantAllModelsUntilRevoked(t *testing.T) {
	root := t.TempDir()
	configPath, paths, store := setupPeerCLIEnvironment(t, root)
	defer store.Close()

	// --until-revoked with an explicit --expires-in is rejected.
	stderr := &bytes.Buffer{}
	if _, err := parsePeerGrantCreateOptions([]string{
		"--requester-node", "node-b", "--backend", "backend-a", "--models", "model",
		"--until-revoked", "--expires-in", "24h", "--acknowledge",
	}, stderr); err == nil {
		t.Fatal("--until-revoked with --expires-in should be rejected")
	}

	createArgs := []string{"grants", "create", "--config", configPath, "--requester-node", "node-b",
		"--backend", "backend-a", "--models", "*", "--until-revoked", "--acknowledge"}
	var output bytes.Buffer
	if err := runPeerCommand(createArgs, &output, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var grant modelconfig.OwnerGrant
	if err := json.Unmarshal(output.Bytes(), &grant); err != nil {
		t.Fatal(err)
	}
	if !grant.ExpiresAt.IsZero() || !modelconfig.OwnerGrantAllModelScope(grant) {
		t.Fatalf("CLI grant is not an until-revoked all-model grant: %+v", grant)
	}
	for _, model := range []string{"model", "other-model", "future/model"} {
		if allowed, err := modelconfig.OwnerGrantAuthorizes(paths["grants"], "node-b", "manage_settings", "backend-a", "target-a", model); err != nil || !allowed {
			t.Fatalf("all-model grant did not authorize %q: %v, %v", model, allowed, err)
		}
	}
	if allowed, err := modelconfig.OwnerGrantAuthorizes(paths["grants"], "node-c", "manage_settings", "backend-a", "target-a", "model"); err != nil || allowed {
		t.Fatalf("all-model grant broadened beyond its requester: %v, %v", allowed, err)
	}
	verifyGrantListed(t, configPath, grant)
	revokeOwnerGrantViaCLI(t, configPath, paths, grant)
}

// setupPeerCLIEnvironment creates the temporary directory structure, writes the peer
// CLI configuration and target config, opens the pairing store and registers the
// node-b member. It returns the config path, the directory paths and the store whose
// lifecycle the caller owns (close via defer).
func setupPeerCLIEnvironment(t *testing.T, root string) (configPath string, paths map[string]string, store *federation.PairingStore) {
	t.Helper()
	paths = map[string]string{}
	for _, name := range []string{"membership", "audit", "grants", "proposals", "operations", "backups", "proposal-store", "target"} {
		path := filepath.Join(root, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		paths[name] = path
	}
	if err := os.WriteFile(filepath.Join(paths["target"], "config.yaml"), []byte("models:\n  model:\n    cmd: llama-server -c 1024\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configContents := fmt.Sprintf(`
listen: 127.0.0.1:8080
default_backend: backend-a
backends:
  backend-a:
    url: http://127.0.0.1:9292
peer:
  node_id: owner
  listen: 127.0.0.1:8081
  tls_cert_file: %q
  tls_key_file: %q
  federation_id: lab.example
  client_ca_file: %q
  client_crl_file: %q
  membership_directory: %q
  audit_directory: %q
  local_backends: [backend-a]
  management_targets: {backend-a: target-a}
  peers:
    node-b:
      token: %q
      manage_settings: true
management:
  listen: 127.0.0.1:8383
  tls_cert_file: %q
  tls_key_file: %q
  preview_token: %q
  write_token: %q
  delegation_token: %q
  proposal_store: {directory: %q, token: %q}
  backup_store: {directory: %q, token: %q, max_backups: 4}
  delegated_store:
    proposal_directory: %q
    operation_directory: %q
    grant_directory: %q
  targets:
    target-a: {directory: %q, filename: config.yaml}
`,
		filepath.Join(root, "node.pem"), filepath.Join(root, "node.key"), filepath.Join(root, "ca.pem"), filepath.Join(root, "ca.crl.pem"), paths["membership"], paths["audit"],
		strings.Repeat("b", 32), filepath.Join(root, "management.pem"), filepath.Join(root, "management.key"),
		strings.Repeat("p", 32), strings.Repeat("w", 32), strings.Repeat("d", 32),
		paths["proposal-store"], strings.Repeat("q", 32), paths["backups"], strings.Repeat("r", 32),
		paths["proposals"], paths["operations"], paths["grants"], paths["target"])
	configPath = filepath.Join(root, "config.yaml")
	if err := os.WriteFile(configPath, []byte(configContents), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := federation.OpenPairingStore(paths["membership"], "lab.example", "owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddMember("node-b", strings.Repeat("a", 64), time.Now()); err != nil {
		t.Fatal(err)
	}
	return
}

// createOwnerGrantViaCLI issues a grant create request and asserts the returned owner
// grant and its immediate authorization.
func createOwnerGrantViaCLI(t *testing.T, configPath string, paths map[string]string) modelconfig.OwnerGrant {
	t.Helper()
	createArgs := []string{"grants", "create", "--config", configPath, "--requester-node", "node-b", "--backend", "backend-a", "--models", "model", "--expires-in", "24h", "--acknowledge"}
	var output bytes.Buffer
	if err := runPeerCommand(createArgs, &output, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var grant modelconfig.OwnerGrant
	if err := json.Unmarshal(output.Bytes(), &grant); err != nil || grant.RequesterNodeID != "node-b" || grant.ApprovedBy != "local_cli" {
		t.Fatalf("CLI owner grant output = %+v, %v", grant, err)
	}
	if allowed, err := modelconfig.OwnerGrantAuthorizes(paths["grants"], "node-b", "manage_settings", "backend-a", "target-a", "model"); err != nil || !allowed {
		t.Fatalf("CLI owner grant did not authorize its exact model: %v, %v", allowed, err)
	}
	return grant
}

// verifyGrantListed asserts the created grant appears in the grants list.
func verifyGrantListed(t *testing.T, configPath string, grant modelconfig.OwnerGrant) {
	t.Helper()
	var grants bytes.Buffer
	if err := runPeerCommand([]string{"grants", "list", "--config", configPath}, &grants, &bytes.Buffer{}); err != nil || !bytes.Contains(grants.Bytes(), []byte(grant.ID)) {
		t.Fatalf("CLI grant list = %s, %v", grants.String(), err)
	}
}

// revokeOwnerGrantViaCLI revokes the grant and asserts it is no longer authorized.
func revokeOwnerGrantViaCLI(t *testing.T, configPath string, paths map[string]string, grant modelconfig.OwnerGrant) {
	t.Helper()
	if err := runPeerCommand([]string{"grants", "revoke", "--config", configPath, "--grant-id", grant.ID}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if allowed, err := modelconfig.OwnerGrantAuthorizes(paths["grants"], "node-b", "manage_settings", "backend-a", "target-a", "model"); err != nil || allowed {
		t.Fatalf("revoked CLI grant remained active: %v, %v", allowed, err)
	}
}

// verifyGrantAudit asserts the owner grant create event is recorded with CLI attribution.
func verifyGrantAudit(t *testing.T, paths map[string]string, grant modelconfig.OwnerGrant) {
	t.Helper()
	audit, err := auditlog.Open(paths["audit"], "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer audit.Close()
	events, err := audit.ListRecent(20)
	if err != nil {
		t.Fatal(err)
	}
	foundGrantAudit := false
	for _, event := range events {
		if event.Action == "owner_grant.create" && event.PrincipalType == "local_cli" && event.LocalAccount != "" && event.TargetID == "target-a" {
			foundGrantAudit = true
		}
	}
	if !foundGrantAudit {
		t.Fatalf("CLI grant audit evidence missing: %+v", events)
	}
}

// TestPeerCLIParseJoinOptionsValidation covers the validation branches of
// parsePeerJoinOptions: exactly one of --url/--discover-node-id, required
// --invitation-file, and --expected-node-id matching --discover-node-id.
func TestPeerCLIParseJoinOptionsValidation(t *testing.T) {
	stderr := &bytes.Buffer{}

	// Both --url and --discover-node-id is rejected.
	if _, err := parsePeerJoinOptions([]string{"--url", "https://example.com", "--discover-node-id", "node-b", "--invitation-file", "invite"}, stderr); err == nil {
		t.Fatal("expected error when both --url and --discover-node-id are supplied")
	}

	// Neither --url nor --discover-node-id is rejected.
	if _, err := parsePeerJoinOptions([]string{"--invitation-file", "invite"}, stderr); err == nil {
		t.Fatal("expected error when neither --url nor --discover-node-id is supplied")
	}

	// Missing --invitation-file is rejected.
	if _, err := parsePeerJoinOptions([]string{"--url", "https://example.com"}, stderr); err == nil {
		t.Fatal("expected error when --invitation-file is missing")
	}

	// --expected-node-id that does not match --discover-node-id is rejected.
	if _, err := parsePeerJoinOptions([]string{"--discover-node-id", "node-b", "--expected-node-id", "node-c", "--invitation-file", "invite"}, stderr); err == nil {
		t.Fatal("expected error when --expected-node-id does not match --discover-node-id")
	}

	// Valid: --url + --invitation-file.
	opts, err := parsePeerJoinOptions([]string{"--url", "https://example.com", "--invitation-file", "invite"}, stderr)
	if err != nil || opts.peerURL != "https://example.com" || opts.discoverNodeID != "" || opts.invitationFile != "invite" {
		t.Fatalf("valid --url case failed: %+v, %v", opts, err)
	}

	// Valid: --discover-node-id + --invitation-file (expected-node-id defaults to discover-node-id).
	opts, err = parsePeerJoinOptions([]string{"--discover-node-id", "node-b", "--invitation-file", "invite"}, stderr)
	if err != nil || opts.discoverNodeID != "node-b" || opts.expectedNodeID != "node-b" || opts.invitationFile != "invite" {
		t.Fatalf("valid --discover-node-id case failed: %+v, %v", opts, err)
	}

	// Valid: --discover-node-id + matching --expected-node-id + --invitation-file.
	opts, err = parsePeerJoinOptions([]string{"--discover-node-id", "node-b", "--expected-node-id", "node-b", "--invitation-file", "invite"}, stderr)
	if err != nil || opts.discoverNodeID != "node-b" || opts.expectedNodeID != "node-b" || opts.invitationFile != "invite" {
		t.Fatalf("valid matching case failed: %+v, %v", opts, err)
	}
}

// TestPeerCLIParseNodeIDArgs covers the missing --node-id error, flag parse
// errors, and the valid resolution path of parsePeerNodeIDArgs.
func TestPeerCLIParseNodeIDArgs(t *testing.T) {
	stderr := &bytes.Buffer{}

	// Missing --node-id is rejected.
	_, _, err := parsePeerNodeIDArgs("peer invite create", "expected node ID", []string{"--config", "/config.yaml"}, stderr)
	if err == nil {
		t.Fatal("expected error when --node-id is missing")
	}

	// Unknown flag is rejected via parsePeerFlags.
	_, _, err = parsePeerNodeIDArgs("peer invite create", "expected node ID", []string{"--unknown"}, stderr)
	if err == nil {
		t.Fatal("expected error for unknown flag")
	}

	// Valid case resolves config path and node ID.
	configPath, nodeID, err := parsePeerNodeIDArgs("peer invite create", "expected node ID", []string{"--config", "/config.yaml", "--node-id", "node-b"}, stderr)
	if err != nil || configPath != "/config.yaml" || nodeID != "node-b" {
		t.Fatalf("valid case failed: %q, %q, %v", configPath, nodeID, err)
	}
}

// TestPeerCLIParseFlags covers unknown flags and unexpected positional arguments
// in parsePeerFlags.
func TestPeerCLIParseFlags(t *testing.T) {
	// Unknown flag is rejected.
	flags := peerFlags("test", &bytes.Buffer{})
	if err := parsePeerFlags(flags, []string{"--unknown"}); err == nil {
		t.Fatal("expected error for unknown flag")
	}

	// Unexpected positional argument is rejected.
	flags2 := peerFlags("test", &bytes.Buffer{})
	if err := parsePeerFlags(flags2, []string{"positional"}); err == nil {
		t.Fatal("expected error for unexpected positional argument")
	}
}

// TestPeerCLIRunCommandUnknownAction covers the unknown action and empty args
// branches of runPeerCommand.
func TestPeerCLIRunCommandUnknownAction(t *testing.T) {
	// Unknown peer action is rejected.
	if err := runPeerCommand([]string{"unknown"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("expected error for unknown peer action")
	}

	// Empty args is rejected.
	if err := runPeerCommand([]string{}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("expected error for empty args")
	}
}

// TestPeerCLISplitOwnerGrantModels covers the empty-part, duplicate, and valid
// branches of splitOwnerGrantModels.
func TestPeerCLISplitOwnerGrantModels(t *testing.T) {
	// Empty string yields nil.
	if models := splitOwnerGrantModels(""); models != nil {
		t.Fatalf("expected nil for empty string, got %v", models)
	}

	// Trailing comma yields nil (empty part).
	if models := splitOwnerGrantModels("model,"); models != nil {
		t.Fatalf("expected nil for trailing comma, got %v", models)
	}

	// Duplicate model yields nil.
	if models := splitOwnerGrantModels("model,model"); models != nil {
		t.Fatalf("expected nil for duplicate, got %v", models)
	}

	// Valid comma-separated models are returned trimmed and deduplicated.
	models := splitOwnerGrantModels("model1, model2")
	if len(models) != 2 || models[0] != "model1" || models[1] != "model2" {
		t.Fatalf("expected [model1 model2], got %v", models)
	}
}

// TestPeerCLIContainsPeerCLIString covers the found, not-found, and empty-list
// branches of containsPeerCLIString.
func TestPeerCLIContainsPeerCLIString(t *testing.T) {
	if !containsPeerCLIString([]string{"a", "b"}, "b") {
		t.Fatal("expected true for found value")
	}
	if containsPeerCLIString([]string{"a", "b"}, "c") {
		t.Fatal("expected false for not found value")
	}
	if containsPeerCLIString([]string{}, "a") {
		t.Fatal("expected false for empty list")
	}
}

// TestPeerCLIRandomCLIGrantID covers the format and uniqueness of
// randomCLIGrantID.
func TestPeerCLIRandomCLIGrantID(t *testing.T) {
	id1, err := randomCLIGrantID()
	if err != nil || len(id1) != 32 {
		t.Fatalf("expected 32-char hex ID, got %q, %v", id1, err)
	}
	for _, c := range id1 {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			t.Fatalf("expected hex chars, got %q", id1)
		}
	}

	id2, err := randomCLIGrantID()
	if err != nil || id1 == id2 {
		t.Fatal("expected different IDs")
	}
}

// TestPeerCLIReadPeerInvitationErrors covers the protection and format error
// paths of readPeerInvitation.
func TestPeerCLIReadPeerInvitationErrors(t *testing.T) {
	// Non-existent file.
	if _, err := readPeerInvitation(filepath.Join(t.TempDir(), "nonexistent")); err == nil {
		t.Fatal("expected error for non-existent file")
	}

	// Directory is not a regular file.
	dir := t.TempDir()
	if _, err := readPeerInvitation(dir); err == nil {
		t.Fatal("expected error for directory")
	}

	// Symlink is rejected.
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("code"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readPeerInvitation(link); err == nil {
		t.Fatal("expected error for symlink")
	}

	// Too-permissive file is rejected.
	perm := filepath.Join(t.TempDir(), "perm")
	if err := os.WriteFile(perm, []byte("code\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readPeerInvitation(perm); err == nil {
		t.Fatal("expected error for too-permissive file")
	}

	// File larger than 4096 bytes is rejected.
	large := filepath.Join(t.TempDir(), "large")
	if err := os.WriteFile(large, bytes.Repeat([]byte("a"), 4097), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPeerInvitation(large); err == nil {
		t.Fatal("expected error for too-large file")
	}

	// Invalid JSON is rejected.
	invalidJSON := filepath.Join(t.TempDir(), "invalid.json")
	if err := os.WriteFile(invalidJSON, []byte("{invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPeerInvitation(invalidJSON); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

// TestPeerCLIFinishPeerCommand covers the flag.ErrHelp no-op and passthrough
// branches of finishPeerCommand.
func TestPeerCLIFinishPeerCommand(t *testing.T) {
	// flag.ErrHelp is converted to nil.
	if err := finishPeerCommand(flag.ErrHelp); err != nil {
		t.Fatalf("expected nil for flag.ErrHelp, got %v", err)
	}

	// Other errors are returned as-is.
	expected := errors.New("some error")
	if err := finishPeerCommand(expected); err != expected {
		t.Fatalf("expected error to be returned as-is, got %v", err)
	}
}

// writePeerCLIConfig writes a minimal valid peer configuration with the
// requested federation/audit fields. cert/key/ca/crl paths are placeholders;
// config.Load does not require them to exist.
func writePeerCLIConfig(t *testing.T, root string, withFederation bool, withAudit bool) string {
	t.Helper()
	certFile := filepath.Join(root, "node.pem")
	keyFile := filepath.Join(root, "node.key")
	caFile := filepath.Join(root, "ca.pem")
	crlFile := filepath.Join(root, "ca.crl.pem")
	membershipDir := filepath.Join(root, "membership")
	auditDir := filepath.Join(root, "audit")
	for _, d := range []string{membershipDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if withAudit {
		if err := os.MkdirAll(auditDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	var config string
	if withFederation && withAudit {
		config = fmt.Sprintf(`
listen: 127.0.0.1:8080
default_backend: local
backends:
  local:
    url: http://127.0.0.1:9292
peer:
  node_id: owner
  listen: 127.0.0.1:9293
  tls_cert_file: %q
  tls_key_file: %q
  federation_id: lab.example
  client_ca_file: %q
  client_crl_file: %q
  membership_directory: %q
  audit_directory: %q
`,
			certFile, keyFile, caFile, crlFile, membershipDir, auditDir)
	} else if withFederation {
		config = fmt.Sprintf(`
listen: 127.0.0.1:8080
default_backend: local
backends:
  local:
    url: http://127.0.0.1:9292
peer:
  node_id: owner
  listen: 127.0.0.1:9293
  tls_cert_file: %q
  tls_key_file: %q
  federation_id: lab.example
  client_ca_file: %q
  client_crl_file: %q
  membership_directory: %q
`,
			certFile, keyFile, caFile, crlFile, membershipDir)
	} else {
		config = `
listen: 127.0.0.1:8080
default_backend: local
backends:
  local:
    url: http://127.0.0.1:9292
`
	}

	configPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath
}

// TestPeerCLIBeginPeerCLIAuditErrors covers the config load, missing
// federation, and missing audit-directory branches of beginPeerCLIAudit.
func TestPeerCLIBeginPeerCLIAuditErrors(t *testing.T) {
	root := t.TempDir()

	// Config load error: non-existent config path.
	_, _, err := beginPeerCLIAudit(filepath.Join(root, "nonexistent.yaml"), "test", "", "", "")
	if err == nil {
		t.Fatal("expected error for non-existent config")
	}

	// Missing federation: config without a Peer section.
	configPath := writePeerCLIConfig(t, root, false, false)
	_, _, err = beginPeerCLIAudit(configPath, "test", "", "", "")
	if err == nil {
		t.Fatal("expected error when federation is not configured")
	}

	// Missing federation: config with Peer but empty FederationID.
	configPath = writePeerCLIConfig(t, root, true, false)
	_, _, err = beginPeerCLIAudit(configPath, "test", "", "", "")
	if err == nil {
		t.Fatal("expected error when federation ID is empty")
	}
}

// TestPeerCLIOpenOwnerGrantConfigErrors covers the config load, missing grant
// policy, and pairing store unavailable branches of openOwnerGrantConfig.
func TestPeerCLIOpenOwnerGrantConfigErrors(t *testing.T) {
	root := t.TempDir()

	// Config load error: non-existent config path.
	_, _, err := openOwnerGrantConfig(filepath.Join(root, "nonexistent.yaml"))
	if err == nil {
		t.Fatal("expected error for non-existent config")
	}

	// Missing federation grant policy: config with federation but no
	// Management.DelegatedStore.GrantDirectory.
	configPath := writePeerCLIConfig(t, root, true, true)
	_, _, err = openOwnerGrantConfig(configPath)
	if err == nil {
		t.Fatal("expected error when federation grant policy is not configured")
	}
}

// TestPeerCLIOpenConfiguredPairingStoreErrors covers the config load, missing
// federation, and pairing store unavailable branches of
// openConfiguredPairingStore.
func TestPeerCLIOpenConfiguredPairingStoreErrors(t *testing.T) {
	root := t.TempDir()

	// Config load error: non-existent config path.
	if _, err := openConfiguredPairingStore(filepath.Join(root, "nonexistent.yaml")); err == nil {
		t.Fatal("expected error for non-existent config")
	}

	// Missing federation: config without a Peer section.
	configPath := writePeerCLIConfig(t, root, false, false)
	if _, err := openConfiguredPairingStore(configPath); err == nil {
		t.Fatal("expected error when federation is not configured")
	}

	// Pairing store unavailable: config with federation but nonexistent
	// membership directory.
	configPath = writePeerCLIConfig(t, root, true, true)
	// Rebuild the config with a missing membership directory.
	configPath2 := filepath.Join(root, "config2.yaml")
	cfgContents := fmt.Sprintf(`
listen: 127.0.0.1:8080
default_backend: local
backends:
  local:
    url: http://127.0.0.1:9292
peer:
  node_id: owner
  listen: 127.0.0.1:9293
  tls_cert_file: %q
  tls_key_file: %q
  federation_id: lab.example
  client_ca_file: %q
  client_crl_file: %q
  membership_directory: %q
  audit_directory: %q
`,
		filepath.Join(root, "node.pem"), filepath.Join(root, "node.key"),
		filepath.Join(root, "ca.pem"), filepath.Join(root, "ca.crl.pem"),
		filepath.Join(root, "no-such-membership"), filepath.Join(root, "audit"))
	if err := os.WriteFile(configPath2, []byte(cfgContents), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openConfiguredPairingStore(configPath2); err == nil {
		t.Fatal("expected error when pairing store is unavailable")
	}
}

// TestPeerCLIWithPeerCLIAuditUnknownOutcome covers the "unknown" outcome path
// in withPeerCLIAudit when the operation returns an error type mapped to
// unknown.
func TestPeerCLIWithPeerCLIAuditUnknownOutcome(t *testing.T) {
	configPath, _ := peerCLIConfig(t)

	var output bytes.Buffer
	err := withPeerCLIAudit(configPath, "test.action", "", "", "", &output, func(out io.Writer) (string, string, string, error) {
		return "", "", "", federation.ErrPairingStore
	})
	if err != federation.ErrPairingStore {
		t.Fatalf("expected federation.ErrPairingStore, got %v", err)
	}
}

// TestPeerCLIInviteRevoke covers the runPeerInviteRevoke path: revoking an
// existing invitation through the CLI.
func TestPeerCLIInviteRevoke(t *testing.T) {
	configPath, store := setupPeerCLIStore(t)
	defer store.Close()

	// Create an invitation.
	if _, err := store.CreateInvitation("node-b", time.Now()); err != nil {
		t.Fatal(err)
	}

	// Revoke it through the CLI.
	var stdout, stderr bytes.Buffer
	if err := runPeerCommand([]string{"invite", "revoke", "--config", configPath, "--node-id", "node-b"}, &stdout, &stderr); err != nil {
		t.Fatalf("invite revoke failed: %v", err)
	}
	if stdout.String() != "invitation canceled\n" {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}

	// Verify the invitation is gone.
	invitations, err := store.ListInvitations(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, inv := range invitations {
		if inv.NodeID == "node-b" {
			t.Fatal("invitation was not revoked")
		}
	}
}

// TestPeerCLIMemberRevoke covers the runPeerMemberRevoke path: revoking an
// existing member through the CLI.
func TestPeerCLIMemberRevoke(t *testing.T) {
	configPath, store := setupPeerCLIStore(t)
	defer store.Close()

	// Add a member.
	if _, err := store.AddMember("node-b", strings.Repeat("a", 64), time.Now()); err != nil {
		t.Fatal(err)
	}

	// Revoke it through the CLI.
	var stdout, stderr bytes.Buffer
	if err := runPeerCommand([]string{"members", "revoke", "--config", configPath, "--node-id", "node-b"}, &stdout, &stderr); err != nil {
		t.Fatalf("member revoke failed: %v", err)
	}
	if stdout.String() != "membership revoked; re-pairing requires a newly issued identity certificate\n" {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}

	// Verify the member is gone.
	if store.IsMember("node-b") {
		t.Fatal("member was not revoked")
	}
}

// TestPeerCLIBeginPeerCLIAuditStoreOpenFailure covers the auditlog.Open failure
// path in beginPeerCLIAudit when the audit directory exists but is not a directory.
func TestPeerCLIBeginPeerCLIAuditStoreOpenFailure(t *testing.T) {
	root := t.TempDir()
	configPath := writePeerCLIConfig(t, root, true, true)
	// Replace the audit directory with a regular file so auditlog.Open fails.
	auditDir := filepath.Join(root, "audit")
	if err := os.RemoveAll(auditDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(auditDir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := beginPeerCLIAudit(configPath, "test.action", "", "", "")
	if err == nil {
		t.Fatal("expected error when audit store cannot be opened")
	}
}

// TestPeerCLIOpenOwnerGrantConfigStoreUnavailable covers the pairing store
// unavailable path in openOwnerGrantConfig when the membership directory does not exist.
func TestPeerCLIOpenOwnerGrantConfigStoreUnavailable(t *testing.T) {
	root := t.TempDir()
	configPath := writePeerCLIConfig(t, root, true, true)
	// Point the config at a nonexistent membership directory.
	missingDir := filepath.Join(root, "no-such-membership")
	contents, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	contents = bytes.ReplaceAll(contents,
		[]byte("membership_directory: "+filepath.Join(root, "membership")),
		[]byte("membership_directory: "+missingDir))
	if err := os.WriteFile(configPath, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = openOwnerGrantConfig(configPath)
	if err == nil {
		t.Fatal("expected error when pairing store is unavailable")
	}
}

// TestPeerCLIWithPeerCLIAuditSuccess covers the success path of withPeerCLIAudit:
// operation writes a payload to its writer, that payload reaches stdout, outcome
// is "succeeded", and no error is returned.
func TestPeerCLIWithPeerCLIAuditSuccess(t *testing.T) {
	configPath, _ := peerCLIConfig(t)

	var stdout bytes.Buffer
	payload := "{\"state\":\"paired\"}"
	err := withPeerCLIAudit(configPath, "pairing.join", "", "", strings.Repeat("a", 32), &stdout, func(out io.Writer) (string, string, string, error) {
		_, writeErr := out.Write([]byte(payload))
		if writeErr != nil {
			return "", "", "", writeErr
		}
		return "", "", "", nil
	})
	if err != nil {
		t.Fatalf("expected no error on success, got %v", err)
	}
	if stdout.String() != payload {
		t.Fatalf("expected payload on stdout, got %q", stdout.String())
	}

	// Verify the audit event was recorded with succeeded outcome.
	auditDir := filepath.Join(filepath.Dir(configPath), "audit")
	audit, err := auditlog.Open(auditDir, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	defer audit.Close()
	events, err := audit.ListRecent(20)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range events {
		if ev.Action == "pairing.join" && ev.Outcome == "succeeded" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected succeeded audit event, got %+v", events)
	}
}

// TestPeerCLIWithPeerCLIAuditFailedOutcome covers the ordinary "failed" outcome
// classification in withPeerCLIAudit: a non-special operation error is returned
// and the audit event records outcome "failed".
func TestPeerCLIWithPeerCLIAuditFailedOutcome(t *testing.T) {
	configPath, _ := peerCLIConfig(t)

	var stdout bytes.Buffer
	expectedErr := errors.New("transient operation failure")
	err := withPeerCLIAudit(configPath, "test.action", "target-a", "model-x", strings.Repeat("a", 32), &stdout, func(out io.Writer) (string, string, string, error) {
		return "target-a", "model-x", strings.Repeat("a", 32), expectedErr
	})
	if !errors.Is(err, expectedErr) {
		t.Fatalf("expected the operation error to be returned, got %v", err)
	}

	// Verify the audit event was recorded with failed outcome.
	auditDir := filepath.Join(filepath.Dir(configPath), "audit")
	audit, err := auditlog.Open(auditDir, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	defer audit.Close()
	events, err := audit.ListRecent(20)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range events {
		if ev.Action == "test.action" && ev.Outcome == "failed" && ev.TargetID == "target-a" && ev.ModelID == "model-x" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected failed audit event, got %+v", events)
	}
}
