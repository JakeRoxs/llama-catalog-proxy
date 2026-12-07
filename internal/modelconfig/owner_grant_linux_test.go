//go:build linux

package modelconfig

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newOwnerGrantFixture(t *testing.T) (string, OwnerGrant) {
	t.Helper()
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	return directory, OwnerGrant{
		ID: "0123456789abcdef0123456789abcdef", RequesterNodeID: "node-b", Action: "manage_settings",
		BackendID: "peer-owner", TargetID: "owner-swap", ModelIDs: []string{"repo/model-a"},
		CreatedAt: now, ExpiresAt: now.Add(time.Hour), ApprovedBy: "oidc_admin",
	}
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

// TestOwnerGrantAllModelScopeAndUntilRevoked covers the all-model wildcard and
// until-revoked (zero expiry) grant semantics: the wildcard matches any model
// on its tuple only, mixed wildcard lists are invalid, an all-model grant
// conflicts with any overlapping same-tuple grant, and an until-revoked grant
// stays valid until revoked without ever lapsing on timestamps.
func TestOwnerGrantAllModelScopeAndUntilRevoked(t *testing.T) {
	directory, grant := newOwnerGrantFixture(t)
	wildcard := grant
	wildcard.ID = "3123456789abcdef0123456789abcdef"
	wildcard.ModelIDs = []string{OwnerGrantAllModels}
	if err := CreateOwnerGrant(directory, wildcard); err != nil {
		t.Fatal(err)
	}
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
	// The all-model grant conflicts with any overlapping same-tuple grant.
	conflict := grant
	conflict.ID = "4123456789abcdef0123456789abcdef"
	if err := CreateOwnerGrant(directory, conflict); !errors.Is(err, ErrOwnerGrantConflict) {
		t.Fatalf("specific grant overlapping an all-model grant error = %v", err)
	}
	otherWildcard := wildcard
	otherWildcard.ID = "5123456789abcdef0123456789abcdef"
	if err := CreateOwnerGrant(directory, otherWildcard); !errors.Is(err, ErrOwnerGrantConflict) {
		t.Fatalf("second all-model grant on the same tuple error = %v", err)
	}
	// Mixed and duplicated wildcard lists are invalid.
	for _, models := range [][]string{{OwnerGrantAllModels, "repo/model-a"}, {OwnerGrantAllModels, OwnerGrantAllModels}} {
		mixed := wildcard
		mixed.ID = "6123456789abcdef0123456789abcdef"
		mixed.ModelIDs = models
		if err := CreateOwnerGrant(directory, mixed); !errors.Is(err, ErrOwnerGrantInvalid) {
			t.Fatalf("mixed wildcard list %v error = %v", models, err)
		}
	}
	// An until-revoked grant never lapses and works until revoked. Tested in a
	// fresh store so the fixture grant and wildcard do not overlap its tuple.
	permanentDirectory := t.TempDir()
	if err := os.Chmod(permanentDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	permanent := grant
	permanent.ID = "7123456789abcdef0123456789abcdef"
	permanent.ModelIDs = []string{"repo/model-a"}
	permanent.ExpiresAt = time.Time{}
	if err := CreateOwnerGrant(permanentDirectory, permanent); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(365 * 24 * time.Hour)
	if allowed, err := OwnerGrantAuthorizesAt(permanentDirectory, "node-b", "manage_settings", "peer-owner", "owner-swap", "repo/model-a", future); err != nil || !allowed {
		t.Fatalf("until-revoked grant lapsed or was rejected: %v, %v", allowed, err)
	}
	// An until-revoked grant conflicts with any new overlapping grant.
	if err := CreateOwnerGrant(permanentDirectory, grant); !errors.Is(err, ErrOwnerGrantConflict) {
		t.Fatalf("new grant overlapping an until-revoked grant error = %v", err)
	}
	if err := RevokeOwnerGrant(permanentDirectory, permanent.ID); err != nil {
		t.Fatal(err)
	}
	grants, err := ListOwnerGrants(permanentDirectory)
	if err != nil {
		t.Fatal(err)
	}
	for _, stored := range grants {
		if stored.ID == permanent.ID {
			t.Fatal("revoked until-revoked grant still stored")
		}
	}
	// A finite existing grant conflicts only while its expiry is ahead of the
	// new grant's creation; a lapsed finite grant does not block a later grant.
	lapsedDirectory := t.TempDir()
	if err := os.Chmod(lapsedDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	finite := grant
	finite.ExpiresAt = time.Now().Add(time.Hour)
	if err := CreateOwnerGrant(lapsedDirectory, finite); err != nil {
		t.Fatal(err)
	}
	later := grant
	later.ID = "9123456789abcdef0123456789abcdef"
	later.CreatedAt = time.Now().Add(2 * time.Hour)
	later.ExpiresAt = later.CreatedAt.Add(time.Hour)
	if err := CreateOwnerGrant(lapsedDirectory, later); err != nil {
		t.Fatalf("lapsed finite grant blocked a later grant: %v", err)
	}
	stored, err := ListOwnerGrants(lapsedDirectory)
	if err != nil || len(stored) != 2 {
		t.Fatalf("listing sequential non-overlapping grants = %d, %v", len(stored), err)
	}
	if allowed, err := OwnerGrantAuthorizesAt(lapsedDirectory, "node-b", "manage_settings", "peer-owner", "owner-swap", "repo/model-a", later.CreatedAt.Add(30*time.Minute)); err != nil || !allowed {
		t.Fatalf("later grant was not usable after prior grant lapsed: %v, %v", allowed, err)
	}
}
