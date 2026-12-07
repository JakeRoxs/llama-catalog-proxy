package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/auditlog"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/discovery"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/federation"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modelconfig"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/proxy"
)

const defaultPeerConfigPath = "/config/config.yaml"

// peerConfigHelpText is the help text for the --config flag used by peer subcommands.
const peerConfigHelpText = "path to YAML configuration"

// peerNodeIDFlag is the CLI flag name for the peer node identity used by peer subcommands.
const peerNodeIDFlag = "node-id"

func runPeerCommand(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: llama-catalog-proxy peer {catalog-grants|config|discover|inference-grants|invite|join|members|grants} ...")
	}
	switch args[0] {
	case "invite":
		return finishPeerCommand(runPeerInviteAction(args[1:], stdout, stderr))
	case "members":
		return finishPeerCommand(runPeerMembersAction(args[1:], stdout, stderr))
	case "join":
		return finishPeerCommand(runPeerJoin(args[1:], stdout, stderr))
	case "discover":
		return finishPeerCommand(runPeerDiscover(args[1:], stdout, stderr))
	case "config":
		return finishPeerCommand(runPeerConfigAction(args[1:], stdout, stderr))
	case "grants":
		return finishPeerCommand(runPeerGrantsAction(args[1:], stdout, stderr))
	case "catalog-grants":
		return finishPeerCommand(runPeerCatalogGrantsAction(args[1:], stdout, stderr))
	case "inference-grants":
		return finishPeerCommand(runPeerInferenceGrantsAction(args[1:], stdout, stderr))
	default:
		return errors.New("unknown peer action")
	}
}

// runPeerInviteAction dispatches the peer invite subcommand group. It preserves the
// exact usage and unknown-action errors of the prior nested dispatch.
func runPeerInviteAction(args []string, stdout, stderr io.Writer) error {
	if len(args) < 1 {
		return errors.New("usage: llama-catalog-proxy peer invite {create|list|revoke} ...")
	}
	switch args[0] {
	case "create":
		return finishPeerCommand(runPeerInviteCreate(args[1:], stdout, stderr))
	case "list":
		return finishPeerCommand(runPeerInviteList(args[1:], stdout, stderr))
	case "revoke":
		return finishPeerCommand(runPeerInviteRevoke(args[1:], stdout, stderr))
	default:
		return errors.New("unknown peer invite action")
	}
}

// runPeerMembersAction dispatches the peer members subcommand group.
func runPeerMembersAction(args []string, stdout, stderr io.Writer) error {
	if len(args) < 1 {
		return errors.New("usage: llama-catalog-proxy peer members {list|revoke} ...")
	}
	switch args[0] {
	case "list":
		return finishPeerCommand(runPeerMembersList(args[1:], stdout, stderr))
	case "revoke":
		return finishPeerCommand(runPeerMemberRevoke(args[1:], stdout, stderr))
	default:
		return errors.New("unknown peer members action")
	}
}

// runPeerConfigAction validates the peer config subcommand arguments.
func runPeerConfigAction(args []string, stdout, stderr io.Writer) error {
	if len(args) < 1 || args[0] != "plan" {
		return errors.New("usage: llama-catalog-proxy peer config plan [--config path]")
	}
	return finishPeerCommand(runPeerConfigPlan(args[1:], stdout, stderr))
}

// runPeerGrantsAction dispatches the peer grants subcommand group.
func runPeerGrantsAction(args []string, stdout, stderr io.Writer) error {
	if len(args) < 1 {
		return errors.New("usage: llama-catalog-proxy peer grants {create|list|revoke} ...")
	}
	switch args[0] {
	case "create":
		return finishPeerCommand(runPeerGrantCreate(args[1:], stdout, stderr))
	case "list":
		return finishPeerCommand(runPeerGrantList(args[1:], stdout, stderr))
	case "revoke":
		return finishPeerCommand(runPeerGrantRevoke(args[1:], stdout, stderr))
	default:
		return errors.New("unknown peer grants action")
	}
}

// runPeerCatalogGrantsAction dispatches the peer catalog-grants subcommand group.
func runPeerCatalogGrantsAction(args []string, stdout, stderr io.Writer) error {
	if len(args) < 1 {
		return errors.New("usage: llama-catalog-proxy peer catalog-grants {create|list|revoke} ...")
	}
	switch args[0] {
	case "create":
		return finishPeerCommand(runPeerCatalogGrantCreate(args[1:], stdout, stderr))
	case "list":
		return finishPeerCommand(runPeerCatalogGrantList(args[1:], stdout, stderr))
	case "revoke":
		return finishPeerCommand(runPeerCatalogGrantRevoke(args[1:], stdout, stderr))
	default:
		return errors.New("unknown peer catalog-grants action")
	}
}

// runPeerInferenceGrantsAction dispatches the peer inference-grants subcommand group.
func runPeerInferenceGrantsAction(args []string, stdout, stderr io.Writer) error {
	if len(args) < 1 {
		return errors.New("usage: llama-catalog-proxy peer inference-grants {create|list|revoke} ...")
	}
	switch args[0] {
	case "create":
		return finishPeerCommand(runPeerInferenceGrantCreate(args[1:], stdout, stderr))
	case "list":
		return finishPeerCommand(runPeerInferenceGrantList(args[1:], stdout, stderr))
	case "revoke":
		return finishPeerCommand(runPeerInferenceGrantRevoke(args[1:], stdout, stderr))
	default:
		return errors.New("unknown peer inference-grants action")
	}
}

func runPeerInviteCreate(args []string, stdout, stderr io.Writer) error {
	configPath, nodeID, err := parsePeerNodeIDArgs("peer invite create", "expected node ID to invite", args, stderr)
	if err != nil {
		return err
	}
	return withPeerCLIAudit(configPath, "pairing.invitation.create", nodeID, "", "", stdout, func(out io.Writer) (string, string, string, error) {
		store, err := openConfiguredPairingStore(configPath)
		if err != nil {
			return "", "", "", err
		}
		defer store.Close()
		invite, err := store.CreateInvitation(nodeID, time.Now())
		if err != nil {
			return "", "", "", err
		}
		return invite.NodeID, "", "", json.NewEncoder(out).Encode(invite)
	})
}

func runPeerInviteList(args []string, stdout, stderr io.Writer) error {
	flags := peerFlags("peer invite list", stderr)
	configPath := flags.String("config", defaultPeerConfigPath, peerConfigHelpText)
	if err := parsePeerFlags(flags, args); err != nil {
		return err
	}
	return withPeerCLIAudit(*configPath, "pairing.invitation.list", "", "", "", stdout, func(out io.Writer) (string, string, string, error) {
		store, err := openConfiguredPairingStore(*configPath)
		if err != nil {
			return "", "", "", err
		}
		defer store.Close()
		invitations, err := store.ListInvitations(time.Now())
		if err != nil {
			return "", "", "", err
		}
		return "", "", "", json.NewEncoder(out).Encode(invitations)
	})
}

func runPeerInviteRevoke(args []string, stdout, stderr io.Writer) error {
	configPath, nodeID, err := parsePeerNodeIDArgs("peer invite revoke", "expected node ID whose invitation to cancel", args, stderr)
	if err != nil {
		return err
	}
	return withPeerCLIAudit(configPath, "pairing.invitation.revoke", nodeID, "", "", stdout, func(out io.Writer) (string, string, string, error) {
		store, err := openConfiguredPairingStore(configPath)
		if err != nil {
			return "", "", "", err
		}
		defer store.Close()
		if err := store.RemoveInvitation(nodeID); err != nil {
			return "", "", "", err
		}
		_, err = io.WriteString(out, "invitation canceled\n")
		return nodeID, "", "", err
	})
}

func runPeerMembersList(args []string, stdout, stderr io.Writer) error {
	flags := peerFlags("peer members list", stderr)
	configPath := flags.String("config", defaultPeerConfigPath, peerConfigHelpText)
	if err := parsePeerFlags(flags, args); err != nil {
		return err
	}
	return withPeerCLIAudit(*configPath, "pairing.members.list", "", "", "", stdout, func(out io.Writer) (string, string, string, error) {
		store, err := openConfiguredPairingStore(*configPath)
		if err != nil {
			return "", "", "", err
		}
		defer store.Close()
		members, err := store.ListMembers()
		if err != nil {
			return "", "", "", err
		}
		return "", "", "", json.NewEncoder(out).Encode(members)
	})
}

func runPeerMemberRevoke(args []string, stdout, stderr io.Writer) error {
	configPath, nodeID, err := parsePeerNodeIDArgs("peer members revoke", "paired node ID to revoke", args, stderr)
	if err != nil {
		return err
	}
	return withPeerCLIAudit(configPath, "pairing.member.revoke", nodeID, "", "", stdout, func(out io.Writer) (string, string, string, error) {
		store, err := openConfiguredPairingStore(configPath)
		if err != nil {
			return "", "", "", err
		}
		defer store.Close()
		if err := store.RemoveMember(nodeID, time.Now()); err != nil {
			return "", "", "", err
		}
		_, err = io.WriteString(out, "membership revoked; re-pairing requires a newly issued identity certificate\n")
		return nodeID, "", "", err
	})
}

// peerGrantCreateOptions holds the validated flags for the peer grants create command.
type peerGrantCreateOptions struct {
	configPath   string
	requester    string
	backend      string
	models       string
	expiresIn    string
	untilRevoked bool
	acknowledge  bool
}

func runPeerGrantCreate(args []string, stdout, stderr io.Writer) error {
	options, err := parsePeerGrantCreateOptions(args, stderr)
	if err != nil {
		return err
	}
	return withPeerCLIAudit(options.configPath, "owner_grant.create", "", "", "", stdout, func(out io.Writer) (string, string, string, error) {
		return createOwnerGrant(options, out)
	})
}

// parsePeerGrantCreateOptions parses and validates the peer grants create flags,
// returning the resolved options or a parse/validation error. An until-revoked
// grant is the explicit opt-in alternative to a finite lifetime and is mutually
// exclusive with an explicitly passed --expires-in.
func parsePeerGrantCreateOptions(args []string, stderr io.Writer) (peerGrantCreateOptions, error) {
	flags := peerFlags("peer grants create", stderr)
	configPath := flags.String("config", defaultPeerConfigPath, peerConfigHelpText)
	requester := flags.String("requester-node", "", "paired requester node ID")
	backend := flags.String("backend", "", "locally owned backend ID")
	models := flags.String("models", "", "comma-separated local model IDs, or * for all models")
	expiresIn := flags.String("expires-in", "30d", "grant lifetime from 5m to 90d")
	untilRevoked := flags.Bool("until-revoked", false, "grant stays valid until revoked instead of expiring")
	acknowledge := flags.Bool("acknowledge", false, "confirm this owner authorization change")
	if err := parsePeerFlags(flags, args); err != nil {
		return peerGrantCreateOptions{}, err
	}
	if *requester == "" || *backend == "" || *models == "" || !*acknowledge {
		return peerGrantCreateOptions{}, errors.New("--requester-node, --backend, --models, and --acknowledge are required")
	}
	expiresInExplicit := false
	flags.Visit(func(flag *flag.Flag) {
		if flag.Name == "expires-in" {
			expiresInExplicit = true
		}
	})
	if *untilRevoked && expiresInExplicit {
		return peerGrantCreateOptions{}, errors.New("--until-revoked cannot be combined with --expires-in")
	}
	return peerGrantCreateOptions{
		configPath:   *configPath,
		requester:    *requester,
		backend:      *backend,
		models:       *models,
		expiresIn:    *expiresIn,
		untilRevoked: *untilRevoked,
		acknowledge:  *acknowledge,
	}, nil
}

// createOwnerGrant validates the owner grant scope and creates the grant. It is the
// focused owner-grant creation/audit path extracted from runPeerGrantCreate; the
// scope, target, model and lifetime validations live in dedicated helpers.
func createOwnerGrant(options peerGrantCreateOptions, out io.Writer) (string, string, string, error) {
	grantConfig, store, err := openOwnerGrantConfig(options.configPath)
	if err != nil {
		return "", "", "", err
	}
	defer store.Close()
	if err := validateOwnerGrantRequester(grantConfig, store, options.requester, options.backend); err != nil {
		return "", "", "", err
	}
	targetID, target, err := resolveOwnerGrantTarget(grantConfig, options.backend)
	if err != nil {
		return "", "", "", err
	}
	modelIDs, err := resolveOwnerGrantModels(target, targetID, options.models)
	if err != nil {
		return "", "", "", err
	}
	sort.Strings(modelIDs)
	created := time.Now().UTC()
	expiresAt, err := ownerGrantExpiry(options, created)
	if err != nil {
		return "", "", "", err
	}
	id, err := randomCLIGrantID()
	if err != nil {
		return "", "", "", errors.New("could not create owner grant")
	}
	grant := modelconfig.OwnerGrant{
		ID: id, RequesterNodeID: options.requester, Action: "manage_settings", BackendID: options.backend, TargetID: targetID,
		ModelIDs: modelIDs, CreatedAt: created, ExpiresAt: expiresAt, ApprovedBy: "local_cli",
	}
	if err := modelconfig.CreateOwnerGrant(grantConfig.Management.DelegatedStore.GrantDirectory, grant); err != nil {
		return "", "", "", err
	}
	return targetID, "", grant.ID, json.NewEncoder(out).Encode(grant)
}

// validateOwnerGrantRequester enforces the static owner scope for the requesting
// peer and confirms the requester is a paired node identity.
func validateOwnerGrantRequester(grantConfig config.Config, store *federation.PairingStore, requester, backend string) error {
	peerGrant, ok := grantConfig.Peer.Peers[requester]
	if !ok || !peerGrant.ManageSettings || !containsPeerCLIString(grantConfig.Peer.LocalBackends, backend) {
		return errors.New("requester lacks the static owner scope or backend is not locally owned")
	}
	if !store.IsMember(requester) {
		return errors.New("requester is not a paired node identity")
	}
	return nil
}

// resolveOwnerGrantTarget maps the backend to its local management target ID and
// resolves the corresponding target configuration entry.
func resolveOwnerGrantTarget(grantConfig config.Config, backend string) (string, config.ManagementTarget, error) {
	targetID, ok := grantConfig.Peer.ManagementTargets[backend]
	if !ok || grantConfig.Management == nil {
		return "", config.ManagementTarget{}, errors.New("backend has no local settings target")
	}
	target, ok := grantConfig.Management.Targets[targetID]
	if !ok {
		return "", config.ManagementTarget{}, errors.New("local management target is unavailable")
	}
	return targetID, target, nil
}

// resolveOwnerGrantModels validates the requested model list: the count bound,
// the wildcard-as-sole-entry rule, and the safe configurability of each model
// on the resolved target.
func resolveOwnerGrantModels(target config.ManagementTarget, targetID, models string) ([]string, error) {
	modelIDs := splitOwnerGrantModels(models)
	if len(modelIDs) == 0 || len(modelIDs) > modelconfig.MaxOwnerGrantModels {
		return nil, errors.New("--models must name between one and 64 models")
	}
	if modelconfig.OwnerGrantAllModelScope(modelconfig.OwnerGrant{ModelIDs: modelIDs}) {
		return modelIDs, nil
	}
	for _, modelID := range modelIDs {
		if modelID == modelconfig.OwnerGrantAllModels {
			return nil, errors.New("--models * must be the only model ID")
		}
		if _, err := modelconfig.ReadSettingsTarget(target.Directory, target.Filename, targetID, modelID); err != nil {
			return nil, errors.New("a requested model is not safely configurable on the target")
		}
	}
	return modelIDs, nil
}

// ownerGrantExpiry resolves the grant expiry from the validated options: an
// until-revoked grant has a zero expiry, a finite grant expires within the
// lifetime bound after creation.
func ownerGrantExpiry(options peerGrantCreateOptions, created time.Time) (time.Time, error) {
	if options.untilRevoked {
		return time.Time{}, nil
	}
	lifetime, err := time.ParseDuration(strings.TrimSpace(options.expiresIn))
	if err != nil || lifetime < 5*time.Minute || lifetime > modelconfig.MaxOwnerGrantLifetime {
		return time.Time{}, errors.New("--expires-in must be between 5m and 90d")
	}
	return created.Add(lifetime), nil
}

func runPeerGrantList(args []string, stdout, stderr io.Writer) error {
	flags := peerFlags("peer grants list", stderr)
	configPath := flags.String("config", defaultPeerConfigPath, peerConfigHelpText)
	if err := parsePeerFlags(flags, args); err != nil {
		return err
	}
	return withPeerCLIAudit(*configPath, "owner_grant.list", "", "", "", stdout, func(out io.Writer) (string, string, string, error) {
		grantConfig, store, err := openOwnerGrantConfig(*configPath)
		if err != nil {
			return "", "", "", err
		}
		defer store.Close()
		grants, err := modelconfig.ListOwnerGrants(grantConfig.Management.DelegatedStore.GrantDirectory)
		if err != nil {
			return "", "", "", err
		}
		return "", "", "", json.NewEncoder(out).Encode(grants)
	})
}

func runPeerGrantRevoke(args []string, stdout, stderr io.Writer) error {
	flags := peerFlags("peer grants revoke", stderr)
	configPath := flags.String("config", defaultPeerConfigPath, peerConfigHelpText)
	grantID := flags.String("grant-id", "", "owner grant ID to revoke")
	if err := parsePeerFlags(flags, args); err != nil {
		return err
	}
	if *grantID == "" {
		return errors.New("--grant-id is required")
	}
	return withPeerCLIAudit(*configPath, "owner_grant.revoke", "", "", *grantID, stdout, func(out io.Writer) (string, string, string, error) {
		grantConfig, store, err := openOwnerGrantConfig(*configPath)
		if err != nil {
			return "", "", *grantID, err
		}
		defer store.Close()
		grants, err := modelconfig.ListOwnerGrants(grantConfig.Management.DelegatedStore.GrantDirectory)
		if err != nil {
			return "", "", *grantID, err
		}
		var targetID, modelID string
		for _, grant := range grants {
			if grant.ID == *grantID {
				targetID = grant.TargetID
				if !modelconfig.OwnerGrantAllModelScope(grant) {
					modelID = strings.Join(grant.ModelIDs, ",")
				}
				break
			}
		}
		if err := modelconfig.RevokeOwnerGrant(grantConfig.Management.DelegatedStore.GrantDirectory, *grantID); err != nil {
			return targetID, modelID, *grantID, err
		}
		_, err = io.WriteString(out, "owner grant revoked\n")
		return targetID, modelID, *grantID, err
	})
}

func openOwnerGrantConfig(configPath string) (config.Config, *federation.PairingStore, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return config.Config{}, nil, err
	}
	if cfg.Peer == nil || cfg.Peer.FederationID == "" || cfg.Management == nil || cfg.Management.DelegatedStore == nil ||
		cfg.Management.DelegatedStore.GrantDirectory == "" {
		return config.Config{}, nil, errors.New("federation grant policy is not configured")
	}
	store, err := federation.OpenPairingStore(cfg.Peer.MembershipDirectory, cfg.Peer.FederationID, cfg.Peer.NodeID)
	if err != nil {
		return config.Config{}, nil, errors.New("pairing store unavailable; run as the proxy service account")
	}
	return cfg, store, nil
}

func beginPeerCLIAudit(configPath, action, targetID, modelID, correlationID string) (*auditlog.Store, *auditlog.Transaction, error) {
	cfg, err := config.Load(configPath)
	if err != nil || cfg.Peer == nil || cfg.Peer.FederationID == "" || cfg.Peer.AuditDirectory == "" {
		return nil, nil, errors.New("protected federation audit store is not configured")
	}
	store, err := auditlog.Open(cfg.Peer.AuditDirectory, cfg.Peer.NodeID)
	if err != nil {
		return nil, nil, errors.New("protected federation audit store unavailable")
	}
	event := auditlog.Event{
		LocalNodeID: cfg.Peer.NodeID, PrincipalType: "local_cli", UserIdentityState: "local_process",
		LocalAccount: auditlog.LocalAccountID(), Action: action, TargetID: targetID, ModelID: modelID,
		CorrelationID: correlationID,
	}
	transaction, err := store.Begin(event)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	return store, transaction, nil
}

func finishPeerCLIAudit(transaction *auditlog.Transaction, outcome, targetID, modelID, correlationID string, operationErr error) error {
	if err := transaction.FinishWith(outcome, targetID, modelID, correlationID); err != nil {
		return fmt.Errorf("audit completion failed; operation outcome may be unknown: %w", err)
	}
	return operationErr
}

func withPeerCLIAudit(configPath, action, targetID, modelID, correlationID string, stdout io.Writer,
	operation func(io.Writer) (string, string, string, error)) error {
	audit, transaction, err := beginPeerCLIAudit(configPath, action, targetID, modelID, correlationID)
	if err != nil {
		return err
	}
	defer audit.Close()
	var output bytes.Buffer
	target, model, correlation, operationErr := operation(&output)
	outcome := "succeeded"
	if operationErr != nil {
		outcome = "failed"
		if errors.Is(operationErr, federation.ErrPairingStore) || errors.Is(operationErr, federation.ErrInvitation) ||
			errors.Is(operationErr, federation.ErrCatalogGrantStore) || errors.Is(operationErr, modelconfig.ErrOwnerGrantStore) ||
			errors.Is(operationErr, auditlog.ErrUnavailable) || errors.Is(operationErr, proxy.ErrComfyUIReleaseUnknown) {
			outcome = "unknown"
		}
	}
	if err := finishPeerCLIAudit(transaction, outcome, target, model, correlation, operationErr); err != nil {
		return err
	}
	if operationErr != nil {
		return operationErr
	}
	_, err = io.Copy(stdout, &output)
	return err
}

func splitOwnerGrantModels(value string) []string {
	seen := make(map[string]bool)
	var models []string
	for _, part := range strings.Split(value, ",") {
		model := strings.TrimSpace(part)
		if model == "" || seen[model] {
			return nil
		}
		seen[model] = true
		models = append(models, model)
	}
	return models
}

func containsPeerCLIString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func randomCLIGrantID() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

// peerJoinOptions holds the validated flags for the peer join command.
type peerJoinOptions struct {
	configPath     string
	peerURL        string
	discoverNodeID string
	expectedNodeID string
	invitationFile string
}

// parsePeerJoinOptions parses and validates the peer join flags, returning the
// resolved options or a parse/validation error. It enforces that exactly one of
// --url or --discover-node-id is supplied together with --invitation-file, and
// that --expected-node-id matches --discover-node-id when both are given.
func parsePeerJoinOptions(args []string, stderr io.Writer) (peerJoinOptions, error) {
	flags := peerFlags("peer join", stderr)
	configPath := flags.String("config", defaultPeerConfigPath, peerConfigHelpText)
	peerURL := flags.String("url", "", "HTTPS origin of the node issuing the invitation")
	discoverNodeID := flags.String("discover-node-id", "", "select the mDNS candidate by exact node ID")
	expectedNodeID := flags.String("expected-node-id", "", "require this node ID from the peer TLS certificate")
	invitationFile := flags.String("invitation-file", "", "owner-only file containing the invitation code")
	if err := parsePeerFlags(flags, args); err != nil {
		return peerJoinOptions{}, err
	}
	if (*peerURL == "") == (*discoverNodeID == "") || *invitationFile == "" {
		return peerJoinOptions{}, errors.New("provide exactly one of --url or --discover-node-id and an --invitation-file; do not pass invitation codes as command arguments")
	}
	if *discoverNodeID != "" {
		if *expectedNodeID != "" && *expectedNodeID != *discoverNodeID {
			return peerJoinOptions{}, errors.New("--expected-node-id must match --discover-node-id")
		}
		*expectedNodeID = *discoverNodeID
	}
	return peerJoinOptions{
		configPath:     *configPath,
		peerURL:        *peerURL,
		discoverNodeID: *discoverNodeID,
		expectedNodeID: *expectedNodeID,
		invitationFile: *invitationFile,
	}, nil
}

// resolveJoinTargetURL resolves the peer endpoint to join, using --url when
// supplied otherwise browsing mDNS candidates and selecting the one whose node
// ID matches --discover-node-id.
func resolveJoinTargetURL(cfg *config.Config, options peerJoinOptions) (string, error) {
	targetURL := options.peerURL
	if options.discoverNodeID != "" {
		if cfg.Peer.Discovery == nil || !cfg.Peer.Discovery.Enabled {
			return "", errors.New("mDNS discovery is not enabled in configuration")
		}
		candidates, err := discovery.Browse(context.Background(), discovery.Settings{
			NodeID: cfg.Peer.NodeID, FederationID: cfg.Peer.FederationID,
			Interface: cfg.Peer.Discovery.Interface, AdvertiseURL: cfg.Peer.Discovery.AdvertiseURL,
		}, 3*time.Second)
		if err != nil {
			return "", err
		}
		targetURL, err = selectPeerCandidate(candidates, options.discoverNodeID)
		if err != nil {
			return "", err
		}
	}
	return targetURL, nil
}

// loadJoinTLSMaterial loads the local peer identity certificate, federation trust
// roots and CRLs required for the mTLS join handshake, preserving the certificate
// -> roots -> CRLs load order.
func loadJoinTLSMaterial(cfg *config.Config) (tls.Certificate, *x509.CertPool, []*x509.RevocationList, error) {
	certificate, err := tls.LoadX509KeyPair(cfg.Peer.TLSCertFile, cfg.Peer.TLSKeyFile)
	if err != nil {
		return tls.Certificate{}, nil, nil, errors.New("could not load local peer identity certificate")
	}
	roots, err := federation.LoadTrustRoots(cfg.Peer.ClientCAFile)
	if err != nil {
		return tls.Certificate{}, nil, nil, errors.New("could not load federation CA bundle")
	}
	crls, err := federation.LoadCRLs(cfg.Peer.ClientCRLFile, cfg.Peer.RevocationMaxAge())
	if err != nil {
		return tls.Certificate{}, nil, nil, errors.New("could not load a fresh federation CRL bundle")
	}
	return certificate, roots, crls, nil
}

// peerJoinRequest contains the values passed to the pairing handshake.
type peerJoinRequest struct {
	targetURL      string
	expectedNodeID string
	invitationCode string
	certificate    tls.Certificate
	roots          *x509.CertPool
	crls           []*x509.RevocationList
	maxCRLAge      time.Duration
}

// joinPeer performs the pairing join against the target endpoint. It wraps any
// JoinExpected failure with the "pairing failed" prefix so callers see a stable
// error string.
func joinPeer(ctx context.Context, store *federation.PairingStore, request peerJoinRequest) (federation.Membership, error) {
	member, err := store.JoinExpected(ctx, request.targetURL, federation.JoinExpectedOptions{
		ExpectedNodeID: request.expectedNodeID,
		Code:           request.invitationCode,
		Certificate:    request.certificate,
		Roots:          request.roots,
		CRLs:           request.crls,
		MaxCRLAge:      request.maxCRLAge,
	})
	if err != nil {
		return federation.Membership{}, fmt.Errorf("pairing failed: %w", err)
	}
	return member, nil
}

func runPeerJoin(args []string, stdout, stderr io.Writer) error {
	options, err := parsePeerJoinOptions(args, stderr)
	if err != nil {
		return err
	}
	code, err := readPeerInvitation(options.invitationFile)
	if err != nil {
		return err
	}
	return withPeerCLIAudit(options.configPath, "pairing.join", "", "", "", stdout, func(out io.Writer) (string, string, string, error) {
		cfg, err := config.Load(options.configPath)
		if err != nil {
			return "", "", "", err
		}
		if cfg.Peer == nil || cfg.Peer.FederationID == "" {
			return "", "", "", errors.New("peer federation identity is not configured")
		}
		targetURL, err := resolveJoinTargetURL(&cfg, options)
		if err != nil {
			return "", "", "", err
		}
		store, err := federation.OpenPairingStore(cfg.Peer.MembershipDirectory, cfg.Peer.FederationID, cfg.Peer.NodeID)
		if err != nil {
			return "", "", "", err
		}
		defer store.Close()
		certificate, roots, crls, err := loadJoinTLSMaterial(&cfg)
		if err != nil {
			return "", "", "", err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		member, err := joinPeer(ctx, store, peerJoinRequest{
			targetURL: targetURL, expectedNodeID: options.expectedNodeID,
			invitationCode: code, certificate: certificate, roots: roots,
			crls: crls, maxCRLAge: cfg.Peer.RevocationMaxAge(),
		})
		if err != nil {
			return "", "", "", err
		}
		return member.NodeID, "", "", json.NewEncoder(out).Encode(map[string]any{"state": "paired", "member": member})
	})
}

func openConfiguredPairingStore(configPath string) (*federation.PairingStore, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	if cfg.Peer == nil || cfg.Peer.FederationID == "" {
		return nil, errors.New("peer federation identity is not configured")
	}
	store, err := federation.OpenPairingStore(cfg.Peer.MembershipDirectory, cfg.Peer.FederationID, cfg.Peer.NodeID)
	if err != nil {
		return nil, errors.New("pairing store unavailable; run as the proxy service account")
	}
	return store, nil
}

func readPeerInvitation(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o077 != 0 || info.Size() > 4096 {
		return "", errors.New("invitation file must be a protected regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 4096 {
		return "", errors.New("could not read invitation file")
	}
	value := strings.TrimSpace(string(data))
	if strings.HasPrefix(value, "{") {
		decoder := json.NewDecoder(strings.NewReader(value))
		decoder.DisallowUnknownFields()
		var invite federation.Invitation
		if decoder.Decode(&invite) != nil || decoder.Decode(new(any)) != io.EOF {
			return "", errors.New("invalid invitation file")
		}
		return invite.Code, nil
	}
	return value, nil
}

func peerFlags(name string, stderr io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	return flags
}

func parsePeerFlags(flags *flag.FlagSet, args []string) error {
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return flag.ErrHelp
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional argument")
	}
	return nil
}

// parsePeerNodeIDArgs parses the shared peer subcommand setup for commands that
// require a --config path and a --node-id. It returns the resolved config path,
// node ID, and any parse or validation error. The action name is used for the
// flag set and usage output; the node ID help text is preserved per command.
func parsePeerNodeIDArgs(action, nodeIDHelpText string, args []string, stderr io.Writer) (configPath, nodeID string, err error) {
	flags := peerFlags(action, stderr)
	configPathVar := flags.String("config", defaultPeerConfigPath, peerConfigHelpText)
	nodeIDVar := flags.String(peerNodeIDFlag, "", nodeIDHelpText)
	if err := parsePeerFlags(flags, args); err != nil {
		return "", "", err
	}
	if *nodeIDVar == "" {
		return "", "", errors.New("--node-id is required")
	}
	return *configPathVar, *nodeIDVar, nil
}

func finishPeerCommand(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}

func peerCommandError(stderr io.Writer, err error) {
	_, _ = fmt.Fprintf(stderr, "peer command failed: %v\n", err)
}
