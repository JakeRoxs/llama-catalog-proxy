// Package correlation tests for AssociateLifecycleEvents.
package correlation

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

var lifecycleAssociationFixtureTime = time.Date(2026, 11, 11, 11, 0, 0, 0, time.UTC)

func lifecycleAssociationEvent(backend, model, oldState, newState string, observedAt time.Time, sourceTime *time.Time) LifecycleTransitionEvidence {
	ref, _ := ModelReference(backend, model)
	return LifecycleTransitionEvidence{
		BackendID:  backend,
		Epoch:      1,
		ModelRef:   ref,
		OldState:   oldState,
		NewState:   newState,
		ObservedAt: observedAt,
		SourceTime: sourceTime,
	}
}

// associateRows calls AssociateLifecycleEvents and returns the resulting rows,
// failing the test on error or an unexpected row count. It consolidates the
// repeated act-and-verify block so each test states only its scenario and the
// behavior it is checking.
func associateRows(t *testing.T, activities []*ActivityRecord, identities []ActivityModelIdentity, events []LifecycleTransitionEvidence, wantCount int) []ActivityLifecycleAssociation {
	t.Helper()
	rows, err := AssociateLifecycleEvents(activities, identities, events, DefaultAssociationWindow())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != wantCount {
		t.Fatalf("expected %d associations, got %d", wantCount, len(rows))
	}
	return rows
}

// newAssociationScenario returns the canonical happy-path inputs for one
// activity, one identity, and one transition event. Defaults: backend/epoch
// "backend"/1, activity "act-1", identity with an exact alias and canonical
// ref, and a starting->ready event whose SourceTime equals the activity
// timestamp (lifecycleAssociationFixtureTime). Tests that need a different
// scenario mutate the returned slices after construction. Tests that need a
// derived event time reference lifecycleAssociationFixtureTime directly.
func newAssociationScenario() ([]*ActivityRecord, []ActivityModelIdentity, []LifecycleTransitionEvidence) {
	ref, _ := ModelReference("backend", "canon")
	actTime := lifecycleAssociationFixtureTime
	activities := []*ActivityRecord{
		{BackendID: "backend", Epoch: 1, ActivityID: "act-1", Timestamp: actTime},
	}
	identities := []ActivityModelIdentity{
		{BackendID: "backend", Epoch: 1, ActivityID: "act-1", ReportedModelRef: ref, CanonicalRef: ref, State: aliasStateExact},
	}
	events := []LifecycleTransitionEvidence{
		{BackendID: "backend", Epoch: 1, ModelRef: ref, OldState: lifecycleStateStarting, NewState: lifecycleStateReady, ObservedAt: actTime, SourceTime: &actTime},
	}
	return activities, identities, events
}

func TestLifecycleAssociationUsesVerifiedCanonicalReference(t *testing.T) {
	alias, _ := ModelReference("backend", "alias")
	canonical, _ := ModelReference("backend", "canonical")
	at := lifecycleAssociationFixtureTime
	activity := &ActivityRecord{BackendID: "backend", Epoch: 1, ActivityID: "1", Timestamp: at, ReportedModelRef: alias}
	identity := ActivityModelIdentity{BackendID: "backend", Epoch: 1, ActivityID: "1", State: aliasStateExact, ReportedModelRef: alias, CanonicalRef: canonical}
	event := LifecycleTransitionEvidence{BackendID: "backend", Epoch: 1, ModelRef: canonical, OldState: "starting", NewState: "ready", ObservedAt: at, SourceTime: &at}
	rows, err := AssociateLifecycleEvents([]*ActivityRecord{activity}, []ActivityModelIdentity{identity}, []LifecycleTransitionEvidence{event}, DefaultAssociationWindow())
	if err != nil || len(rows) != 1 || rows[0].MatchedEventCount != 1 || rows[0].Kind != lifecycleAssociationKind {
		t.Fatalf("verified alias/canonical association failed: rows=%+v error=%v", rows, err)
	}
	if rows[0].LifecycleState != "unknown" || rows[0].RequestIDMapping != "unsupported" {
		t.Fatal("catalog identity implied historical state or request identity")
	}
}

func TestAssociateLifecycleEventsSourceTimeWithinWindow(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	eventTime := lifecycleAssociationFixtureTime.Add(time.Second)
	events[0].ObservedAt = eventTime
	events[0].SourceTime = &eventTime
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationKind {
		t.Fatalf("kind = %q, want %q", r.Kind, lifecycleAssociationKind)
	}
	if r.MatchedEventCount != 1 {
		t.Fatalf("matched count = %d, want 1", r.MatchedEventCount)
	}
	if !r.FirstEventTime.Equal(eventTime) || !r.LastEventTime.Equal(eventTime) {
		t.Fatalf("event times = %v %v, want %v", r.FirstEventTime, r.LastEventTime, eventTime)
	}
	if r.LifecycleState != "unknown" {
		t.Fatalf("lifecycle_state = %q, want unknown", r.LifecycleState)
	}
	if r.ClockAlignmentUnverified != true {
		t.Fatal("clock_alignment_unverified should be true")
	}
	if r.UpstreamGeneration != "unknown" {
		t.Fatalf("upstream_generation = %q", r.UpstreamGeneration)
	}
	if r.RequestIDMapping != "unsupported" {
		t.Fatalf("request_id_mapping = %q", r.RequestIDMapping)
	}
	if r.ExecutionAttribution != "unverified" {
		t.Fatalf("execution_attribution = %q", r.ExecutionAttribution)
	}
	if r.Attribution != "catalog_declared" {
		t.Fatalf("attribution = %q", r.Attribution)
	}
	if r.Reason != "" {
		t.Fatalf("reason should be empty for valid association, got %q", r.Reason)
	}
	// No raw model ID leaked.
	if strings.Contains(r.CanonicalRef, "canon") {
		t.Fatal("canonical_ref must be opaque hash")
	}
}

func TestAssociateLifecycleEventsObservedAtOnlyUnavailable(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	observedTime := lifecycleAssociationFixtureTime.Add(time.Second)
	// No SourceTime: only local ObservedAt -> unavailable.
	events[0].ObservedAt = observedTime
	events[0].SourceTime = nil
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationUnavailable {
		t.Fatalf("kind = %q, want unavailable", r.Kind)
	}
	if r.Reason != lifecycleAssociationReasonSourceTimeUnavailable {
		t.Fatalf("reason = %q, want source_time_unavailable", r.Reason)
	}
	// MatchedEventCount is zero when no valid SourceTime is in the window;
	// the observed transition count is reported separately.
	if r.MatchedEventCount != 0 {
		t.Fatalf("matched count = %d, want 0 (no valid source clock in window)", r.MatchedEventCount)
	}
	if r.ObservedEventCount != 1 {
		t.Fatalf("observed count = %d, want 1 (scoped transition metadata)", r.ObservedEventCount)
	}
	if !r.FirstEventTime.IsZero() || !r.LastEventTime.IsZero() {
		t.Fatal("first/last event time should be zero when no source clock")
	}
}

func TestAssociateLifecycleEventsWrongModelNoMatch(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// Event for a different model ref: no match.
	otherRef, _ := ModelReference("backend", "other")
	events[0].ModelRef = otherRef
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationUnavailable {
		t.Fatalf("kind = %q, want unavailable", r.Kind)
	}
	if r.Reason != lifecycleAssociationReasonNoMatchingEvent {
		t.Fatalf("reason = %q, want no_matching_event", r.Reason)
	}
}

func TestAssociateLifecycleEventsWrongBackendOrEpochNoMatch(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// Identity with wrong epoch: not found by (backend, epoch, ActivityID) key.
	identities[0].Epoch = 2
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationUnavailable {
		t.Fatalf("kind = %q, want unavailable", r.Kind)
	}
	// Wrong epoch means the identity is not resolved by key lookup.
	if r.Reason != lifecycleAssociationReasonIdentityUnresolved {
		t.Fatalf("reason = %q, want identity_unresolved", r.Reason)
	}
}

func TestAssociateLifecycleEventsAmbiguousIdentityUnknown(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// Ambiguous identity: no winner, no match.
	identities[0].State = aliasStateAmbiguous
	identities[0].CanonicalRef = ""
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationUnavailable {
		t.Fatalf("kind = %q, want unavailable", r.Kind)
	}
	if r.CanonicalRef != "" {
		t.Fatal("ambiguous identity must omit canonical_ref")
	}
}

func TestAssociateLifecycleEventsMultipleTransitions(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// Two transitions for the same model, both SourceTimes in window.
	earlier := lifecycleAssociationFixtureTime.Add(-time.Second)
	later := lifecycleAssociationFixtureTime.Add(time.Second)
	events[0].ObservedAt = earlier
	events[0].SourceTime = &earlier
	events = append(events, LifecycleTransitionEvidence{
		BackendID: "backend", Epoch: 1, ModelRef: events[0].ModelRef,
		OldState: lifecycleStateReady, NewState: lifecycleStateStopping,
		ObservedAt: later, SourceTime: &later,
	})
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationKind {
		t.Fatalf("kind = %q, want %q", r.Kind, lifecycleAssociationKind)
	}
	if r.MatchedEventCount != 2 {
		t.Fatalf("matched count = %d, want 2", r.MatchedEventCount)
	}
}

func TestAssociateLifecycleEventsSourceConflictNotMerged(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// Same SourceEventID with different payloads: conflict, not merged.
	events[0].SourceEventID = "evt-1"
	events = append(events, LifecycleTransitionEvidence{
		BackendID: "backend", Epoch: 1, ModelRef: events[0].ModelRef,
		OldState: lifecycleStateReady, NewState: lifecycleStateStopping,
		ObservedAt: lifecycleAssociationFixtureTime, SourceTime: &lifecycleAssociationFixtureTime, SourceEventID: "evt-1",
	})
	r := associateRows(t, activities, identities, events, 1)[0]
	// A conflicting identity never emits an approximate association.
	if r.Kind != lifecycleAssociationUnavailable {
		t.Fatalf("kind = %q, want unavailable (conflicting identity)", r.Kind)
	}
	if !r.Conflict {
		t.Fatal("conflict should be flagged for duplicate source event ID with different payload")
	}
	if r.MatchedEventCount != 0 {
		t.Fatalf("matched count = %d, want 0 (conflict, no approx)", r.MatchedEventCount)
	}
	if r.ObservedEventCount != 1 {
		t.Fatalf("observed count = %d, want 1 (distinct scoped event)", r.ObservedEventCount)
	}
}

func TestAssociateLifecycleEventsReceiptVsSourceClockOrder(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// Receipt order: event B (later SourceTime) received before event A
	// (earlier SourceTime). Out-of-order SourceTimes sort stably for
	// first/last.
	later := lifecycleAssociationFixtureTime.Add(time.Second)
	earlier := lifecycleAssociationFixtureTime.Add(-time.Second)
	events[0].SourceTime = &later
	events = append(events, LifecycleTransitionEvidence{
		BackendID: "backend", Epoch: 1, ModelRef: events[0].ModelRef,
		OldState: lifecycleStateReady, NewState: lifecycleStateStopping,
		ObservedAt: lifecycleAssociationFixtureTime, SourceTime: &earlier,
	})
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationKind {
		t.Fatalf("kind = %q, want %q", r.Kind, lifecycleAssociationKind)
	}
	// FirstEventTime should be the earliest SourceTime (lifecycleAssociationFixtureTime - 1s), not the
	// first-received (lifecycleAssociationFixtureTime + 1s).
	if !r.FirstEventTime.Equal(lifecycleAssociationFixtureTime.Add(-time.Second)) {
		t.Fatalf("first event time = %v, want %v (stable sort by SourceTime)", r.FirstEventTime, lifecycleAssociationFixtureTime.Add(-time.Second))
	}
	if !r.LastEventTime.Equal(lifecycleAssociationFixtureTime.Add(time.Second)) {
		t.Fatalf("last event time = %v, want %v", r.LastEventTime, lifecycleAssociationFixtureTime.Add(time.Second))
	}
}

func TestAssociateLifecycleEventsInvalidFieldsReturnError(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// Invalid old state.
	events[0].OldState = "invalid_state"
	if _, err := AssociateLifecycleEvents(activities, identities, events, DefaultAssociationWindow()); err == nil {
		t.Fatal("expected error for invalid event old state")
	}
	// Invalid model ref (non-empty, malformed).
	events[0].OldState = lifecycleStateStarting
	events[0].ModelRef = "model-short"
	if _, err := AssociateLifecycleEvents(activities, identities, events, DefaultAssociationWindow()); err == nil {
		t.Fatal("expected error for invalid event model ref")
	}
}

func TestAssociateLifecycleEventsPointerCopies(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	eventTime := lifecycleAssociationFixtureTime.Add(time.Second)
	events[0].SourceTime = &eventTime
	r := associateRows(t, activities, identities, events, 1)[0]
	// Save original values before mutating inputs.
	originalEventTime := eventTime
	originalWindowStart := lifecycleAssociationFixtureTime.Add(-2 * time.Second)
	// Output times are copies: mutating input after the call must not change
	// output.
	newTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	events[0].ObservedAt = newTime
	*events[0].SourceTime = newTime
	activities[0].Timestamp = newTime
	if !r.FirstEventTime.Equal(originalEventTime) {
		t.Fatal("output first event time changed after input mutation")
	}
	if !r.LastEventTime.Equal(originalEventTime) {
		t.Fatal("output last event time changed after input mutation")
	}
	if !r.WindowStart.Equal(originalWindowStart) {
		t.Fatal("output window start changed after input mutation")
	}
}

func TestAssociateLifecycleEventsBounds(t *testing.T) {
	// Too many events.
	tooMany := make([]LifecycleTransitionEvidence, lifecycleAssociationMaxEvents+1)
	for i := range tooMany {
		ref, _ := ModelReference("b", fmt.Sprintf("model-%d", i))
		tooMany[i] = LifecycleTransitionEvidence{
			BackendID: "b", Epoch: 1, ModelRef: ref,
			OldState: lifecycleStateStarting, NewState: lifecycleStateReady,
			ObservedAt: lifecycleAssociationFixtureTime,
		}
	}
	if _, err := AssociateLifecycleEvents(nil, nil, tooMany, DefaultAssociationWindow()); err == nil {
		t.Fatal("expected error for over-bound events")
	}
	// Too many activities.
	tooManyAct := make([]*ActivityRecord, 1001)
	for i := range tooManyAct {
		tooManyAct[i] = &ActivityRecord{BackendID: "b", Epoch: 1, ActivityID: fmt.Sprintf("%d", i), Timestamp: lifecycleAssociationFixtureTime}
	}
	if _, err := AssociateLifecycleEvents(tooManyAct, nil, nil, DefaultAssociationWindow()); err == nil {
		t.Fatal("expected error for over-bound activities")
	}
	// Window out of range.
	if _, err := AssociateLifecycleEvents(nil, nil, nil, AssociationWindow{Before: -1, After: 2 * time.Second}); err == nil {
		t.Fatal("expected error for negative before window")
	}
	if _, err := AssociateLifecycleEvents(nil, nil, nil, AssociationWindow{Before: 2 * time.Second, After: time.Minute + time.Second}); err == nil {
		t.Fatal("expected error for after window > 1 minute")
	}
}

func TestAssociateLifecycleEventsConcurrentPure(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	eventTime := lifecycleAssociationFixtureTime.Add(time.Second)
	events[0].SourceTime = &eventTime
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows, err := AssociateLifecycleEvents(activities, identities, events, DefaultAssociationWindow())
			if err != nil || len(rows) != 1 {
				t.Errorf("concurrent call failed: err=%v len=%d", err, len(rows))
			}
		}()
	}
	wg.Wait()
}

func TestAssociateLifecycleEventsNoHistoricalInference(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// A ready event near the activity must not set state at activity to
	// ready; it remains unknown.
	events[0].OldState = lifecycleStateStopping
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationKind {
		t.Fatalf("kind = %q, want %q", r.Kind, lifecycleAssociationKind)
	}
	if r.LifecycleState != "unknown" {
		t.Fatalf("lifecycle_state = %q, want unknown even with nearby ready event", r.LifecycleState)
	}
}

func TestAssociateLifecycleEventsEmptyModelRefUnknown(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// Empty event ModelRef: cannot match any identity.
	identities[0].ReportedModelRef = ""
	identities[0].CanonicalRef = ""
	events[0].ModelRef = ""
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationUnavailable {
		t.Fatalf("kind = %q, want unavailable", r.Kind)
	}
}

func TestAssociateLifecycleEventsJSONNoSecretLeak(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	events[0].SourceEventID = "secret-event-id"
	rows := associateRows(t, activities, identities, events, 1)
	assertNoSecretLeak(t, rows)
}

func TestAssociateLifecycleEventsSourceTimeOutsideWindow(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// SourceTime far outside the window.
	outside := lifecycleAssociationFixtureTime.Add(time.Hour)
	events[0].SourceTime = &outside
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationUnavailable {
		t.Fatalf("kind = %q, want unavailable", r.Kind)
	}
	if r.Reason != lifecycleAssociationReasonOutsideWindow {
		t.Fatalf("reason = %q, want outside_window", r.Reason)
	}
}

func TestAssociateLifecycleEventsShuffledIdentityOrder(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	eventTime := lifecycleAssociationFixtureTime.Add(time.Second)
	events[0].SourceTime = &eventTime
	// Identities are in reverse order relative to activities. Map lookup by
	// (backend, epoch, ActivityID) must match each activity to its own
	// identity, not by positional index.
	// activities[0] is act-1; prepend act-2 so activities = [act-2, act-1].
	act2 := &ActivityRecord{BackendID: "backend", Epoch: 1, ActivityID: "act-2", Timestamp: lifecycleAssociationFixtureTime}
	activities = append([]*ActivityRecord{act2}, activities[0])
	// identities = [act-1, act-2] (reverse relative to activities = [act-2, act-1]).
	identities = append(identities, ActivityModelIdentity{
		BackendID: "backend", Epoch: 1, ActivityID: "act-2",
		ReportedModelRef: events[0].ModelRef, CanonicalRef: events[0].ModelRef, State: aliasStateExact,
	})
	rows := associateRows(t, activities, identities, events, 2)
	for _, r := range rows {
		if r.Kind != lifecycleAssociationKind {
			t.Fatalf("kind = %q for %s, want %q", r.Kind, r.ActivityID, lifecycleAssociationKind)
		}
		if r.MatchedEventCount != 1 {
			t.Fatalf("matched count = %d for %s, want 1", r.MatchedEventCount, r.ActivityID)
		}
		if r.ObservedEventCount != 1 {
			t.Fatalf("observed count = %d for %s, want 1", r.ObservedEventCount, r.ActivityID)
		}
		if !r.FirstEventTime.Equal(eventTime) || !r.LastEventTime.Equal(eventTime) {
			t.Fatalf("event times = %v %v for %s, want %v", r.FirstEventTime, r.LastEventTime, r.ActivityID, eventTime)
		}
	}
}

func TestAssociateLifecycleEventsCrossBackendNoBorrow(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	eventTime := lifecycleAssociationFixtureTime.Add(time.Second)
	// Activity on backend-a, identity on backend-b (same ActivityID). Must not
	// borrow the identity across backends.
	activities[0].BackendID = "backend-a"
	identities[0].BackendID = "backend-b"
	events[0].BackendID = "backend-a"
	events[0].SourceTime = &eventTime
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationUnavailable {
		t.Fatalf("kind = %q, want unavailable (cross-backend borrow)", r.Kind)
	}
	if r.Reason != lifecycleAssociationReasonIdentityUnresolved {
		t.Fatalf("reason = %q, want identity_unresolved", r.Reason)
	}
}

func TestAssociateLifecycleEventsDuplicateIdentityAmbiguous(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// Two identical identities for the same (backend, epoch, ActivityID):
	// ambiguous, no winner is picked even if identical.
	identities = append(identities, identities[0])
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationUnavailable {
		t.Fatalf("kind = %q, want unavailable (ambiguous identity)", r.Kind)
	}
	if r.Reason != lifecycleAssociationReasonIdentityUnresolved {
		t.Fatalf("reason = %q, want identity_unresolved", r.Reason)
	}
	if r.CanonicalRef != "" {
		t.Fatal("ambiguous identity must omit canonical_ref")
	}
}

func TestAssociateLifecycleEventsConflictingActivityUnavailable(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// An activity with IdentityConflict is never merged.
	activities[0].IdentityConflict = true
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationUnavailable {
		t.Fatalf("kind = %q, want unavailable (conflicted activity)", r.Kind)
	}
	if r.Reason != lifecycleAssociationReasonIdentityUnresolved {
		t.Fatalf("reason = %q, want identity_unresolved", r.Reason)
	}
}

func TestAssociateLifecycleEventsRawReportedModelRefRejected(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// The activity carries a raw model label (secret) instead of an opaque
	// ref. It must be validated before output and not copied raw.
	activities[0].ReportedModelRef = "raw-model-label"
	rows := associateRows(t, activities, identities, events, 1)
	r := rows[0]
	if r.Kind != lifecycleAssociationUnavailable {
		t.Fatalf("kind = %q, want unavailable (invalid reported model ref)", r.Kind)
	}
	// Raw secret must not be copied to output.
	if r.ReportedModelRef != "" {
		t.Fatal("reported_model_ref must be blank for invalid raw ref")
	}
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "raw-model-label") {
		t.Fatal("raw model label must not appear in JSON output")
	}
}

func TestAssociateLifecycleEventsZeroSourceTimeRejected(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// A non-nil SourceTime that is zero is invalid and rejected.
	zeroTime := time.Time{}
	events[0].SourceTime = &zeroTime
	if _, err := AssociateLifecycleEvents(activities, identities, events, DefaultAssociationWindow()); err == nil {
		t.Fatal("expected error for zero source time")
	}
}

func TestAssociateLifecycleEventsOversizedSourceEventIDRejected(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// SourceEventID over 256 bytes is rejected.
	oversized := strings.Repeat("a", 257)
	events[0].SourceEventID = oversized
	if _, err := AssociateLifecycleEvents(activities, identities, events, DefaultAssociationWindow()); err == nil {
		t.Fatal("expected error for oversized source event id")
	}
}

func TestAssociateLifecycleEventsDuplicateSourceEventIDCountsOnce(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	eventTime := lifecycleAssociationFixtureTime.Add(time.Second)
	// Same SourceEventID with identical payload: exact replay is deduplicated
	// and must not inflate the count.
	events[0].SourceTime = &eventTime
	events[0].SourceEventID = "evt-1"
	events = append(events, LifecycleTransitionEvidence{
		BackendID: "backend", Epoch: 1, ModelRef: events[0].ModelRef,
		OldState: lifecycleStateStarting, NewState: lifecycleStateReady,
		ObservedAt: lifecycleAssociationFixtureTime, SourceTime: &eventTime, SourceEventID: "evt-1",
	})
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationKind {
		t.Fatalf("kind = %q, want %q", r.Kind, lifecycleAssociationKind)
	}
	if r.MatchedEventCount != 1 {
		t.Fatalf("matched count = %d, want 1 (exact replay deduped)", r.MatchedEventCount)
	}
	if r.ObservedEventCount != 1 {
		t.Fatalf("observed count = %d, want 1 (distinct scoped event)", r.ObservedEventCount)
	}
	// Source event id (secret) must not be serialized.
	rows := []ActivityLifecycleAssociation{r}
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "evt-1") {
		t.Fatal("source event id must not appear in JSON output")
	}
}

func TestAssociateLifecycleEventsConflictingSourceEventIDNoApprox(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	eventTime := lifecycleAssociationFixtureTime.Add(time.Second)
	// Same SourceEventID with different SourceTime: conflicting payload,
	// mark conflict and never emit an approximate association.
	events[0].SourceEventID = "evt-1"
	events = append(events, LifecycleTransitionEvidence{
		BackendID: "backend", Epoch: 1, ModelRef: events[0].ModelRef,
		OldState: lifecycleStateReady, NewState: lifecycleStateStopping,
		ObservedAt: lifecycleAssociationFixtureTime, SourceTime: &eventTime, SourceEventID: "evt-1",
	})
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationUnavailable {
		t.Fatalf("kind = %q, want unavailable (conflict, no approx)", r.Kind)
	}
	if !r.Conflict {
		t.Fatal("conflict should be flagged for conflicting source event ID payload")
	}
	if r.MatchedEventCount != 0 {
		t.Fatalf("matched count = %d, want 0 (conflict)", r.MatchedEventCount)
	}
}

func TestAssociateLifecycleEventsOneInWindowMatchedOneObservedTwo(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	inWindow := lifecycleAssociationFixtureTime.Add(time.Second)
	outWindow := lifecycleAssociationFixtureTime.Add(time.Hour)
	// Two events: one SourceTime in the window, one outside. Matched count is
	// one (only the in-window event), observed count is two.
	events[0].SourceTime = &inWindow
	events = append(events, LifecycleTransitionEvidence{
		BackendID: "backend", Epoch: 1, ModelRef: events[0].ModelRef,
		OldState: lifecycleStateReady, NewState: lifecycleStateStopping,
		ObservedAt: lifecycleAssociationFixtureTime, SourceTime: &outWindow,
	})
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationKind {
		t.Fatalf("kind = %q, want %q", r.Kind, lifecycleAssociationKind)
	}
	if r.MatchedEventCount != 1 {
		t.Fatalf("matched count = %d, want 1 (one event in window)", r.MatchedEventCount)
	}
	if r.ObservedEventCount != 2 {
		t.Fatalf("observed count = %d, want 2 (two scoped events)", r.ObservedEventCount)
	}
	if !r.FirstEventTime.Equal(inWindow) || !r.LastEventTime.Equal(inWindow) {
		t.Fatalf("event times = %v %v, want %v", r.FirstEventTime, r.LastEventTime, inWindow)
	}
}

func TestAssociateLifecycleEventsNoSourceTimeMatchedZeroObservedN(t *testing.T) {
	activities, identities, events := newAssociationScenario()
	// Three events, none with SourceTime. Matched count is zero; observed
	// count reports the scoped transition metadata.
	events[0].SourceTime = nil
	events = append(events, LifecycleTransitionEvidence{
		BackendID: "backend", Epoch: 1, ModelRef: events[0].ModelRef,
		OldState: lifecycleStateReady, NewState: lifecycleStateStopping,
		ObservedAt: lifecycleAssociationFixtureTime,
	})
	events = append(events, LifecycleTransitionEvidence{
		BackendID: "backend", Epoch: 1, ModelRef: events[0].ModelRef,
		OldState: lifecycleStateStopping, NewState: lifecycleStateUnknown,
		ObservedAt: lifecycleAssociationFixtureTime,
	})
	r := associateRows(t, activities, identities, events, 1)[0]
	if r.Kind != lifecycleAssociationUnavailable {
		t.Fatalf("kind = %q, want unavailable", r.Kind)
	}
	if r.Reason != lifecycleAssociationReasonSourceTimeUnavailable {
		t.Fatalf("reason = %q, want source_time_unavailable", r.Reason)
	}
	if r.MatchedEventCount != 0 {
		t.Fatalf("matched count = %d, want 0 (no source time)", r.MatchedEventCount)
	}
	if r.ObservedEventCount != 3 {
		t.Fatalf("observed count = %d, want 3 (scoped transition metadata)", r.ObservedEventCount)
	}
	if !r.FirstEventTime.IsZero() || !r.LastEventTime.IsZero() {
		t.Fatal("first/last event time should be zero when no source clock")
	}
}

// assertNoSecretLeak verifies that no serialized association row contains the
// source event id (a secret) or the raw model ID. It inspects the JSON value
// tree rather than field names so that opaque refs cannot leak raw labels.
func assertNoSecretLeak(t *testing.T, rows []ActivityLifecycleAssociation) {
	t.Helper()
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	// Unmarshal into maps so we inspect values, not field names.
	var raw []map[string]interface{}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	for _, row := range raw {
		for _, v := range row {
			if s, ok := v.(string); ok {
				if strings.Contains(s, "secret-event-id") {
					t.Fatal("source event id (secret) must not appear in JSON output")
				}
				if strings.Contains(s, "canon") {
					t.Fatal("raw model ID must not appear in JSON output")
				}
			}
		}
	}
}
