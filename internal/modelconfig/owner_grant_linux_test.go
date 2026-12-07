//go:build linux

package modelconfig

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newOwnerGrantStoreDirectory(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	return directory
}

func newOwnerGrantFixture(t *testing.T) (string, OwnerGrant) {
	t.Helper()
	directory := newOwnerGrantStoreDirectory(t)
	now := time.Now().UTC()
	return directory, OwnerGrant{
		ID: "0123456789abcdef0123456789abcdef", RequesterNodeID: "node-b", Action: "manage_settings",
		BackendID: "peer-owner", TargetID: "owner-swap", ModelIDs: []string{"repo/model-a"},
		CreatedAt: now, ExpiresAt: now.Add(time.Hour), ApprovedBy: "oidc_admin",
	}
}

// createOwnerGrantWildcard stores an all-model wildcard grant derived from base
// and returns it for further assertions.
func createOwnerGrantWildcard(t *testing.T, directory string, base OwnerGrant) OwnerGrant {
	t.Helper()
	wildcard := base
	wildcard.ID = "3123456789abcdef0123456789abcdef"
	wildcard.ModelIDs = []string{OwnerGrantAllModels}
	if err := CreateOwnerGrant(directory, wildcard); err != nil {
		t.Fatal(err)
	}
	return wildcard
}

func TestOwnerGrantStoreIsTargetAndModelScopedAndRevocable(t *testing.T) {
	directory, grant := newOwnerGrantFixture(t)
	if err := ValidateOwnerGrantStore(directory); err != nil {
		t.Fatal(err)
	}
	if err := CreateOwnerGrant(directory, grant); err != nil {
		t.Fatal(err)
	}
	if allowed, err := OwnerGrantAuthorizesAt(directory, "node-b", "manage_settings", "backend-a", "target-a", "model-a", grant.ExpiresAt.Add(time.Second)); err != nil || allowed {
		t.Fatalf("expired owner grant authorization = %v, %v", allowed, err)
	}
	grants, err := ListOwnerGrants(directory)
	if err != nil || len(grants) != 1 || grants[0].ID != grant.ID {
		t.Fatalf("stored grants = %+v, %v", grants, err)
	}
	for _, test := range []struct {
		requester, action, backend, target, model string
		want                                      bool
	}{
		{"node-b", "manage_settings", "peer-owner", "owner-swap", "repo/model-a", true},
		{"node-c", "manage_settings", "peer-owner", "owner-swap", "repo/model-a", false},
		{"node-b", "manage_settings", "peer-other", "owner-swap", "repo/model-a", false},
		{"node-b", "manage_settings", "peer-owner", "other-target", "repo/model-a", false},
		{"node-b", "manage_settings", "peer-owner", "owner-swap", "repo/model-b", false},
		{"node-b", "inference", "peer-owner", "owner-swap", "repo/model-a", false},
	} {
		allowed, err := OwnerGrantAuthorizes(directory, test.requester, test.action, test.backend, test.target, test.model)
		if err != nil || allowed != test.want {
			t.Fatalf("grant check %+v = %v, %v", test, allowed, err)
		}
	}
	if err := RevokeOwnerGrant(directory, grant.ID); err != nil {
		t.Fatal(err)
	}
	if allowed, err := OwnerGrantAuthorizes(directory, "node-b", "manage_settings", "peer-owner", "owner-swap", "repo/model-a"); err != nil || allowed {
		t.Fatalf("revoked grant authorization = %v, %v", allowed, err)
	}
	if err := RevokeOwnerGrant(directory, grant.ID); !errors.Is(err, ErrOwnerGrantNotFound) {
		t.Fatalf("duplicate revoke error = %v", err)
	}
}

func TestOwnerGrantStoreRejectsOverlappingAndInvalidGrants(t *testing.T) {
	directory, grant := newOwnerGrantFixture(t)
	if err := CreateOwnerGrant(directory, grant); err != nil {
		t.Fatal(err)
	}
	overlap := grant
	overlap.ID = "1123456789abcdef0123456789abcdef"
	overlap.ModelIDs = []string{"repo/model-a", "repo/model-b"}
	if err := CreateOwnerGrant(directory, overlap); !errors.Is(err, ErrOwnerGrantConflict) {
		t.Fatalf("overlapping grant error = %v", err)
	}
	invalid := grant
	invalid.ID = "2123456789abcdef0123456789abcdef"
	invalid.ModelIDs = []string{"../outside"}
	if err := CreateOwnerGrant(directory, invalid); !errors.Is(err, ErrOwnerGrantInvalid) {
		t.Fatalf("invalid model grant error = %v", err)
	}
	if err := ValidateOwnerGrantStore(filepath.Join(directory, "missing")); !errors.Is(err, ErrOwnerGrantStore) {
		t.Fatalf("missing grant directory error = %v", err)
	}
}

// TestOwnerGrantAllModelScopeAuthorizesTupleOnly covers the all-model wildcard:
// it matches any model on its tuple only, never broadens beyond its requester
// or target, and rejects invalid model IDs.
func TestOwnerGrantAllModelScopeAuthorizesTupleOnly(t *testing.T) {
	directory, grant := newOwnerGrantFixture(t)
	wildcard := createOwnerGrantWildcard(t, directory, grant)
	for _, model := range []string{"repo/model-a", "repo/model-b", "future/model"} {
		if allowed, err := OwnerGrantAuthorizes(directory, "node-b", "manage_settings", "peer-owner", "owner-swap", model); err != nil || !allowed {
			t.Fatalf("wildcard grant did not authorize %q: %v, %v", model, allowed, err)
		}
	}
	if allowed, err := OwnerGrantAuthorizes(directory, "node-c", "manage_settings", "peer-owner", "owner-swap", "repo/model-a"); err != nil || allowed {
		t.Fatalf("wildcard grant broadened beyond its requester: %v, %v", allowed, err)
	}
	if allowed, err := OwnerGrantAuthorizes(directory, "node-b", "manage_settings", "peer-owner", "other-target", "repo/model-a"); err != nil || allowed {
		t.Fatalf("wildcard grant broadened beyond its target: %v, %v", allowed, err)
	}
	if OwnerGrantAllows(wildcard, "node-b", "manage_settings", "peer-owner", "owner-swap", "", time.Now()) ||
		OwnerGrantAllows(wildcard, "node-b", "manage_settings", "peer-owner", "owner-swap", "../model", time.Now()) {
		t.Fatal("wildcard grant authorized an invalid model ID")
	}
}

// TestOwnerGrantAllModelScopeConflicts covers the conflict semantics: an
// all-model grant conflicts with any overlapping same-tuple grant, including a
// second all-model grant on the same tuple.
func TestOwnerGrantAllModelScopeConflicts(t *testing.T) {
	directory, grant := newOwnerGrantFixture(t)
	createOwnerGrantWildcard(t, directory, grant)
	conflict := grant
	conflict.ID = "4123456789abcdef0123456789abcdef"
	if err := CreateOwnerGrant(directory, conflict); !errors.Is(err, ErrOwnerGrantConflict) {
		t.Fatalf("specific grant overlapping an all-model grant error = %v", err)
	}
	otherWildcard := grant
	otherWildcard.ID = "5123456789abcdef0123456789abcdef"
	otherWildcard.ModelIDs = []string{OwnerGrantAllModels}
	if err := CreateOwnerGrant(directory, otherWildcard); !errors.Is(err, ErrOwnerGrantConflict) {
		t.Fatalf("second all-model grant on the same tuple error = %v", err)
	}
}

// TestOwnerGrantMixedWildcardListsInvalid covers the rule that the wildcard is
// valid only as the sole ModelIDs entry: mixed and duplicated wildcard lists
// are rejected as invalid.
func TestOwnerGrantMixedWildcardListsInvalid(t *testing.T) {
	directory, grant := newOwnerGrantFixture(t)
	for _, models := range [][]string{{OwnerGrantAllModels, "repo/model-a"}, {OwnerGrantAllModels, OwnerGrantAllModels}} {
		mixed := grant
		mixed.ID = "6123456789abcdef0123456789abcdef"
		mixed.ModelIDs = models
		if err := CreateOwnerGrant(directory, mixed); !errors.Is(err, ErrOwnerGrantInvalid) {
			t.Fatalf("mixed wildcard list %v error = %v", models, err)
		}
	}
}

// TestOwnerGrantUntilRevokedNeverLapses covers the until-revoked opt-in: a
// zero-expiry grant stays valid until revoked without ever lapsing on
// timestamps, conflicts with any new overlapping grant, and is removed on
// revoke. Tested in a fresh store so the fixture grant does not overlap its
// tuple.
func TestOwnerGrantUntilRevokedNeverLapses(t *testing.T) {
	directory := newOwnerGrantStoreDirectory(t)
	_, grant := newOwnerGrantFixture(t)
	permanent := grant
	permanent.ID = "7123456789abcdef0123456789abcdef"
	permanent.ModelIDs = []string{"repo/model-a"}
	permanent.ExpiresAt = time.Time{}
	if err := CreateOwnerGrant(directory, permanent); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(365 * 24 * time.Hour)
	if allowed, err := OwnerGrantAuthorizesAt(directory, "node-b", "manage_settings", "peer-owner", "owner-swap", "repo/model-a", future); err != nil || !allowed {
		t.Fatalf("until-revoked grant lapsed or was rejected: %v, %v", allowed, err)
	}
	if err := CreateOwnerGrant(directory, grant); !errors.Is(err, ErrOwnerGrantConflict) {
		t.Fatalf("new grant overlapping an until-revoked grant error = %v", err)
	}
	if err := RevokeOwnerGrant(directory, permanent.ID); err != nil {
		t.Fatal(err)
	}
	grants, err := ListOwnerGrants(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, stored := range grants {
		if stored.ID == permanent.ID {
			t.Fatal("revoked until-revoked grant still stored")
		}
	}
}

// TestOwnerGrantLapsedFiniteGrantDoesNotBlockLater covers the rule that a finite
// existing grant conflicts only while its expiry is ahead of the new grant's
// creation; a lapsed finite grant does not block a later grant.
func TestOwnerGrantLapsedFiniteGrantDoesNotBlockLater(t *testing.T) {
	directory := newOwnerGrantStoreDirectory(t)
	_, grant := newOwnerGrantFixture(t)
	finite := grant
	finite.ExpiresAt = time.Now().Add(time.Hour)
	if err := CreateOwnerGrant(directory, finite); err != nil {
		t.Fatal(err)
	}
	later := grant
	later.ID = "9123456789abcdef0123456789abcdef"
	later.CreatedAt = time.Now().Add(2 * time.Hour)
	later.ExpiresAt = later.CreatedAt.Add(time.Hour)
	if err := CreateOwnerGrant(directory, later); err != nil {
		t.Fatalf("lapsed finite grant blocked a later grant: %v", err)
	}
	stored, err := ListOwnerGrants(directory)
	if err != nil || len(stored) != 2 {
		t.Fatalf("listing sequential non-overlapping grants = %d, %v", len(stored), err)
	}
	if allowed, err := OwnerGrantAuthorizesAt(directory, "node-b", "manage_settings", "peer-owner", "owner-swap", "repo/model-a", later.CreatedAt.Add(30*time.Minute)); err != nil || !allowed {
		t.Fatalf("later grant was not usable after prior grant lapsed: %v, %v", allowed, err)
	}
}
