package correlation

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

// associateAndCheck calls AssociateActivities and requires a non-error result
// with exactly wantCount associations. It returns the associations so each test
// can assert on per-association details.
func associateAndCheck(t *testing.T, activities []*ActivityRecord, samples []TimedDeviceSample, window AssociationWindow, wantCount int) []ActivityDeviceAssociation {
	t.Helper()
	result, err := AssociateActivities(activities, samples, window)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result) != wantCount {
		t.Fatalf("expected %d associations, got %d", wantCount, len(result))
	}
	return result
}

// associateExpectError calls AssociateActivities and requires a non-nil error.
// msg labels the invalid input being validated.
func associateExpectError(t *testing.T, activities []*ActivityRecord, samples []TimedDeviceSample, window AssociationWindow, msg string) {
	t.Helper()
	_, err := AssociateActivities(activities, samples, window)
	if err == nil {
		t.Fatal(msg)
	}
}

func TestAssociationDefaultWindow(t *testing.T) {
	w := DefaultAssociationWindow()
	if w.Before != 2*time.Second || w.After != 2*time.Second {
		t.Fatalf("default window = %+v, want 2s/2s", w)
	}
}

func TestAssociationTimestampRangeAndDeclaredWindow(t *testing.T) {
	// UnixNano wraps outside its narrow representable range; timestamps must
	// remain actual instants rather than wrapping into an unrelated century.
	at := time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC)
	activity := &ActivityRecord{BackendID: "backend", Epoch: 1, ActivityID: "1", Timestamp: at}
	samples := []TimedDeviceSample{
		{BackendID: "backend", Epoch: 1, DeviceID: "gpu-abcd", Timestamp: at},
		{BackendID: "backend", Epoch: 1, DeviceID: "gpu-abcd", Timestamp: at.Add(time.Second)},
	}
	rows := associateAndCheck(t, []*ActivityRecord{activity}, samples, DefaultAssociationWindow(), 1)
	r := rows[0]
	if r.MatchedSampleCount != 2 || r.ObservedMinIntervalMS == nil || *r.ObservedMinIntervalMS != 1000 {
		t.Fatal("lost source timestamps or observed cadence")
	}
	if !r.WindowStart.Equal(at.Add(-2*time.Second)) || !r.WindowEnd.Equal(at.Add(2*time.Second)) || r.LifecycleState != "unknown" {
		t.Fatal("window or lifecycle uncertainty missing")
	}
}

func TestAssociationSameBackendEpochWithinWindow(t *testing.T) {
	activityTime := fixtureTime
	sampleTime := activityTime.Add(time.Second)

	activities := []*ActivityRecord{
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: activityTime},
	}
	samples := []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: sampleTime},
	}

	result := associateAndCheck(t, activities, samples, DefaultAssociationWindow(), 1)
	if result[0].Kind != "approximate_time_window" {
		t.Fatalf("kind = %q, want approximate_time_window", result[0].Kind)
	}
	if result[0].MatchedSampleCount != 1 {
		t.Fatalf("matched count = %d, want 1", result[0].MatchedSampleCount)
	}
	if !result[0].FirstSampleTime.Equal(sampleTime) {
		t.Fatalf("first sample time = %v, want %v", result[0].FirstSampleTime, sampleTime)
	}
	if !result[0].LastSampleTime.Equal(sampleTime) {
		t.Fatalf("last sample time = %v, want %v", result[0].LastSampleTime, sampleTime)
	}
	// With 1 sample, interval stats should be nil.
	if result[0].ObservedMinIntervalMS != nil || result[0].ObservedMaxIntervalMS != nil {
		t.Fatal("interval stats should be nil with 1 sample")
	}
	// Uncertainty fields always serialized.
	if result[0].Attribution != "shared_resource_only" {
		t.Fatalf("attribution = %q, want shared_resource_only", result[0].Attribution)
	}
	if result[0].RequestIDMapping != "unsupported" {
		t.Fatalf("request_id_mapping = %q, want unsupported", result[0].RequestIDMapping)
	}
	if result[0].UpstreamGeneration != "unknown" {
		t.Fatalf("upstream_generation = %q, want unknown", result[0].UpstreamGeneration)
	}
	if !result[0].ClockAlignmentUnverified {
		t.Fatal("clock_alignment_unverified should be true")
	}
	if !result[0].ExecutionDeviceUnverified {
		t.Fatal("execution_device_unverified should be true")
	}
}

func TestAssociationDifferentBackend(t *testing.T) {
	activityTime := fixtureTime
	sampleTime := activityTime.Add(time.Second)

	activities := []*ActivityRecord{
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: activityTime},
	}
	samples := []TimedDeviceSample{
		{BackendID: "backend-2", Epoch: 1, DeviceID: "gpu-1", Timestamp: sampleTime},
	}

	associateAndCheck(t, activities, samples, DefaultAssociationWindow(), 0)
}

func TestAssociationDifferentEpoch(t *testing.T) {
	activityTime := fixtureTime
	sampleTime := activityTime.Add(time.Second)

	activities := []*ActivityRecord{
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: activityTime},
	}
	samples := []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 2, DeviceID: "gpu-1", Timestamp: sampleTime},
	}

	associateAndCheck(t, activities, samples, DefaultAssociationWindow(), 0)
}

func TestAssociationOutOfOrderAndDuplicates(t *testing.T) {
	activityTime := fixtureTime
	t1 := activityTime.Add(-time.Second)
	t2 := activityTime.Add(time.Second)
	t3 := activityTime.Add(time.Second) // duplicate of t2

	activities := []*ActivityRecord{
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: activityTime},
	}
	samples := []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: t3}, // duplicate
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: t1},
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: t2},
	}

	result := associateAndCheck(t, activities, samples, DefaultAssociationWindow(), 1)
	if result[0].MatchedSampleCount != 2 {
		t.Fatalf("matched count = %d, want 2 (deduped)", result[0].MatchedSampleCount)
	}
	if !result[0].FirstSampleTime.Equal(t1) {
		t.Fatalf("first sample time = %v, want %v", result[0].FirstSampleTime, t1)
	}
	if !result[0].LastSampleTime.Equal(t2) {
		t.Fatalf("last sample time = %v, want %v", result[0].LastSampleTime, t2)
	}
	if result[0].ObservedMinIntervalMS == nil || result[0].ObservedMaxIntervalMS == nil {
		t.Fatal("interval stats should be set with 2+ samples")
	}
	// Interval: t2 - t1 = 2 seconds = 2000ms
	if *result[0].ObservedMinIntervalMS != 2000 || *result[0].ObservedMaxIntervalMS != 2000 {
		t.Fatalf("interval stats = %d/%d, want 2000/2000", *result[0].ObservedMinIntervalMS, *result[0].ObservedMaxIntervalMS)
	}
}

func TestAssociationMultipleActivitiesDeviceAmbiguity(t *testing.T) {
	t1 := fixtureTime
	t2 := fixtureTime.Add(time.Second)

	activities := []*ActivityRecord{
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: t1},
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-2", Timestamp: t2},
	}
	samples := []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: t1},
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: t2},
	}

	result := associateAndCheck(t, activities, samples, DefaultAssociationWindow(), 2)
	if result[0].ActivityID != "act-1" || result[1].ActivityID != "act-2" {
		t.Fatalf("unexpected order: %v/%v", result[0].ActivityID, result[1].ActivityID)
	}
}

func TestAssociationOneSampleNilIntervalStats(t *testing.T) {
	activityTime := fixtureTime
	sampleTime := activityTime.Add(time.Second)

	activities := []*ActivityRecord{
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: activityTime},
	}
	samples := []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: sampleTime},
	}

	result := associateAndCheck(t, activities, samples, DefaultAssociationWindow(), 1)
	if result[0].ObservedMinIntervalMS != nil || result[0].ObservedMaxIntervalMS != nil {
		t.Fatal("interval stats should be nil with 1 sample")
	}
}

func TestAssociationZeroSamples(t *testing.T) {
	activities := []*ActivityRecord{
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: fixtureTime},
	}
	samples := []TimedDeviceSample{}

	associateAndCheck(t, activities, samples, DefaultAssociationWindow(), 0)
}

func TestAssociationIdentityConflict(t *testing.T) {
	activityTime := fixtureTime
	sampleTime := activityTime.Add(time.Second)

	activities := []*ActivityRecord{
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: activityTime, IdentityConflict: true},
	}
	samples := []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: sampleTime},
	}

	result := associateAndCheck(t, activities, samples, DefaultAssociationWindow(), 1)
	if result[0].Kind != "unavailable" {
		t.Fatalf("kind = %q, want unavailable (identity conflict)", result[0].Kind)
	}
}

func TestAssociationInputValidation(t *testing.T) {
	// Nil activity.
	associateExpectError(t, []*ActivityRecord{nil}, nil, DefaultAssociationWindow(), "expected error for nil activity")

	// Empty backend ID.
	associateExpectError(t, []*ActivityRecord{{BackendID: "", Epoch: 1, ActivityID: "act-1", Timestamp: fixtureTime}}, nil, DefaultAssociationWindow(), "expected error for empty backend ID")

	// Empty activity ID.
	associateExpectError(t, []*ActivityRecord{{BackendID: "backend-1", Epoch: 1, ActivityID: "", Timestamp: fixtureTime}}, nil, DefaultAssociationWindow(), "expected error for empty activity ID")

	// Zero timestamp.
	associateExpectError(t, []*ActivityRecord{{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: time.Time{}}}, nil, DefaultAssociationWindow(), "expected error for zero timestamp")

	// Non-positive epoch.
	associateExpectError(t, []*ActivityRecord{{BackendID: "backend-1", Epoch: 0, ActivityID: "act-1", Timestamp: fixtureTime}}, nil, DefaultAssociationWindow(), "expected error for non-positive epoch")

	// Invalid device ID (not gpu- prefix).
	associateExpectError(t, nil, []TimedDeviceSample{{BackendID: "backend-1", Epoch: 1, DeviceID: "invalid", Timestamp: fixtureTime}}, DefaultAssociationWindow(), "expected error for invalid device ID")

	// Zero sample timestamp.
	associateExpectError(t, nil, []TimedDeviceSample{{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: time.Time{}}}, DefaultAssociationWindow(), "expected error for zero sample timestamp")

	// Non-positive sample epoch.
	associateExpectError(t, nil, []TimedDeviceSample{{BackendID: "backend-1", Epoch: 0, DeviceID: "gpu-1", Timestamp: fixtureTime}}, DefaultAssociationWindow(), "expected error for non-positive sample epoch")
}

func TestAssociationPolicyValidation(t *testing.T) {
	// Negative before.
	associateExpectError(t, nil, nil, AssociationWindow{Before: -time.Second, After: 2 * time.Second}, "expected error for negative before")

	// Negative after.
	associateExpectError(t, nil, nil, AssociationWindow{Before: 2 * time.Second, After: -time.Second}, "expected error for negative after")

	// Before > 1 minute.
	associateExpectError(t, nil, nil, AssociationWindow{Before: time.Minute + time.Second, After: 2 * time.Second}, "expected error for before > 1 minute")

	// After > 1 minute.
	associateExpectError(t, nil, nil, AssociationWindow{Before: 2 * time.Second, After: time.Minute + time.Second}, "expected error for after > 1 minute")
}

func TestAssociationBounds(t *testing.T) {
	// Too many activities.
	activities := make([]*ActivityRecord, 1001)
	for i := range activities {
		activities[i] = &ActivityRecord{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: fixtureTime}
	}
	associateExpectError(t, activities, nil, DefaultAssociationWindow(), "expected error for too many activities")

	// Too many samples.
	samples := make([]TimedDeviceSample, 4097)
	for i := range samples {
		samples[i] = TimedDeviceSample{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: fixtureTime}
	}
	associateExpectError(t, nil, samples, DefaultAssociationWindow(), "expected error for too many samples")

	// Too many devices per backend/epoch (distinct device IDs).
	samples = make([]TimedDeviceSample, 9)
	for i := range samples {
		samples[i] = TimedDeviceSample{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-" + string(rune('1'+i)), Timestamp: fixtureTime}
	}
	associateExpectError(t, nil, samples, DefaultAssociationWindow(), "expected error for too many devices per backend/epoch")
}

func TestAssociationWindowBoundaries(t *testing.T) {
	activityTime := fixtureTime
	window := AssociationWindow{Before: 0, After: 0} // point window

	// Sample exactly at activity time should match.
	samples := []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: activityTime},
	}
	activities := []*ActivityRecord{
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: activityTime},
	}

	result, err := AssociateActivities(activities, samples, window)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result) != 1 || result[0].Kind != "approximate_time_window" {
		t.Fatalf("expected match at exact timestamp, got %d results", len(result))
	}

	// Sample 1ns before should not match with point window: unavailable row.
	samples = []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: activityTime.Add(-time.Nanosecond)},
	}
	result, err = AssociateActivities(activities, samples, window)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result) != 1 || result[0].Kind != "unavailable" || result[0].MatchedSampleCount != 0 {
		t.Fatalf("expected 1 unavailable association for sample before point window, got %d results kind=%q count=%d", len(result), result[0].Kind, result[0].MatchedSampleCount)
	}

	// Sample 1ns after should not match with point window: unavailable row.
	samples = []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: activityTime.Add(time.Nanosecond)},
	}
	result, err = AssociateActivities(activities, samples, window)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result) != 1 || result[0].Kind != "unavailable" || result[0].MatchedSampleCount != 0 {
		t.Fatalf("expected 1 unavailable association for sample after point window, got %d results kind=%q count=%d", len(result), result[0].Kind, result[0].MatchedSampleCount)
	}
}

func TestAssociationNoModelIDInOutput(t *testing.T) {
	activityTime := fixtureTime
	sampleTime := activityTime.Add(time.Second)

	activities := []*ActivityRecord{
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: activityTime, ModelID: "secret-model"},
	}
	samples := []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: sampleTime},
	}

	result := associateAndCheck(t, activities, samples, DefaultAssociationWindow(), 1)

	// JSON marshaling should not contain the model ID or route.
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("json marshal error: %v", err)
	}
	if strings.Contains(string(encoded), "secret-model") {
		t.Fatal("model ID leaked in output")
	}
	if strings.Contains(string(encoded), "route") {
		t.Fatal("route field should not be in output")
	}
}

func TestAssociationStableOrder(t *testing.T) {
	t1 := fixtureTime
	t2 := fixtureTime.Add(time.Second)

	activities := []*ActivityRecord{
		{BackendID: "backend-2", Epoch: 1, ActivityID: "act-2", Timestamp: t2},
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: t1},
	}
	samples := []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: t1},
		{BackendID: "backend-2", Epoch: 1, DeviceID: "gpu-2", Timestamp: t2},
	}

	result := associateAndCheck(t, activities, samples, DefaultAssociationWindow(), 2)
	// Should be sorted by backend, then activity ID.
	if result[0].BackendID != "backend-1" || result[1].BackendID != "backend-2" {
		t.Fatalf("unexpected order: %v/%v", result[0].BackendID, result[1].BackendID)
	}
}

func TestAssociationConcurrent(t *testing.T) {
	activityTime := fixtureTime
	sampleTime := activityTime.Add(time.Second)

	activities := []*ActivityRecord{
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: activityTime},
	}
	samples := []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: sampleTime},
	}

	var wg sync.WaitGroup
	results := make([][]ActivityDeviceAssociation, 10)
	errs := make([]error, 10)

	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = AssociateActivities(activities, samples, DefaultAssociationWindow())
		}(i)
	}
	wg.Wait()

	for i := 0; i < 10; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent call %d error: %v", i, errs[i])
		}
		if len(results[i]) != 1 {
			t.Fatalf("concurrent call %d: expected 1 association, got %d", i, len(results[i]))
		}
		if results[i][0].Kind != "approximate_time_window" {
			t.Fatalf("concurrent call %d: unexpected kind %q", i, results[i][0].Kind)
		}
	}
}

func TestAssociationInvalidDeviceID(t *testing.T) {
	// Device ID not starting with "gpu-".
	associateExpectError(t, nil, []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "invalid-device", Timestamp: fixtureTime},
	}, DefaultAssociationWindow(), "expected error for invalid device ID format")

	// Device ID "gpu-" with no digits.
	associateExpectError(t, nil, []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-", Timestamp: fixtureTime},
	}, DefaultAssociationWindow(), "expected error for device ID with no digits")
}

func TestAssociationNoMatchingSamples(t *testing.T) {
	activityTime := fixtureTime
	// Sample far outside the window.
	sampleTime := activityTime.Add(10 * time.Minute)

	activities := []*ActivityRecord{
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: activityTime},
	}
	samples := []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: sampleTime},
	}

	result := associateAndCheck(t, activities, samples, DefaultAssociationWindow(), 1)
	if result[0].Kind != "unavailable" {
		t.Fatalf("kind = %q, want unavailable", result[0].Kind)
	}
	if result[0].MatchedSampleCount != 0 {
		t.Fatalf("matched count = %d, want 0", result[0].MatchedSampleCount)
	}
}

func TestAssociationSubMillisecondInterval(t *testing.T) {
	activityTime := fixtureTime
	// Two samples 1000ns apart (sub-millisecond).
	t1 := activityTime.Add(-time.Nanosecond * 500)
	t2 := activityTime.Add(time.Nanosecond * 500)

	activities := []*ActivityRecord{
		{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: activityTime},
	}
	samples := []TimedDeviceSample{
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: t1},
		{BackendID: "backend-1", Epoch: 1, DeviceID: "gpu-1", Timestamp: t2},
	}

	result := associateAndCheck(t, activities, samples, DefaultAssociationWindow(), 1)
	// Interval is 1000ns = 0ms (integer division). Sub-millisecond spacing
	// yields 0ms, not a rate.
	if *result[0].ObservedMinIntervalMS != 0 || *result[0].ObservedMaxIntervalMS != 0 {
		t.Fatalf("interval stats = %d/%d, want 0/0 (sub-millisecond)", *result[0].ObservedMinIntervalMS, *result[0].ObservedMaxIntervalMS)
	}
}

func TestAssociationErrorsAreFinite(t *testing.T) {
	// All error returns must be non-nil and finite (not panics).
	associateExpectError(t, nil, nil, AssociationWindow{Before: -time.Second, After: 2 * time.Second}, "expected finite error for negative window")

	associateExpectError(t, []*ActivityRecord{nil}, nil, DefaultAssociationWindow(), "expected finite error for nil activity")

	associateExpectError(t, nil, []TimedDeviceSample{{BackendID: "", Epoch: 1, DeviceID: "gpu-1", Timestamp: fixtureTime}}, DefaultAssociationWindow(), "expected finite error for empty sample backend ID")

	// Ensure no panic on oversized inputs.
	activities := make([]*ActivityRecord, 1001)
	for i := range activities {
		activities[i] = &ActivityRecord{BackendID: "backend-1", Epoch: 1, ActivityID: "act-1", Timestamp: fixtureTime}
	}
	associateExpectError(t, activities, nil, DefaultAssociationWindow(), "expected error for too many activities")
}
