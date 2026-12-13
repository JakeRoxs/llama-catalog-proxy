package benchmark

import (
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/modelconfig"
)

func TestApplyExperimentTimeBudget(t *testing.T) {
	maxSeconds := int(MaxRunDuration / time.Second)
	base := ExperimentSettings{TimeBudgetSeconds: 2}
	for _, tc := range []struct {
		value   string
		want    int
		wantErr bool
	}{
		{"1", 1, false},
		{strconv.Itoa(maxSeconds), maxSeconds, false},
		{"0", base.TimeBudgetSeconds, true},
		{strconv.Itoa(maxSeconds + 1), base.TimeBudgetSeconds, true},
		{strconv.Itoa(int(^uint(0)>>1)) + "0", base.TimeBudgetSeconds, true},
		{"invalid", base.TimeBudgetSeconds, true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			got, err := applyExperimentValue(base, "time_budget_seconds", tc.value)
			if (err != nil) != tc.wantErr || got.TimeBudgetSeconds != tc.want {
				t.Fatalf("got budget %d, err %v; want budget %d, error=%t", got.TimeBudgetSeconds, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestExperimentProfilesAreVersionedAndDefensiveCopies(t *testing.T) {
	profiles := ExperimentProfiles()
	if len(profiles) < 2 {
		t.Fatalf("registered profiles = %d, want at least two", len(profiles))
	}
	profile := profiles[0]
	if profile.SchemaVersion != ExperimentProfileSchemaVersion || profile.ID == "" {
		t.Fatalf("profile identity/version = %+v", profile)
	}
	profiles[0].Name = "mutated"
	again, ok := ExperimentProfileByID(profile.ID)
	if !ok || again.Name == "mutated" {
		t.Fatalf("registry was mutable through returned profile: %+v", again)
	}
	if again.Base.Retrieval != nil {
		again.Base.Retrieval.Corpus = "mutated"
		fresh, _ := ExperimentProfileByID(profile.ID)
		if fresh.Base.Retrieval.Corpus == "mutated" {
			t.Fatal("retrieval settings were shared with registry")
		}
	}
}

func TestExperimentProfileClonesTypedServerSettings(t *testing.T) {
	contextSize := int32(8192)
	profile := cloneExperimentProfile(ExperimentProfile{
		ServerSettings: &modelconfig.CommandSettings{ContextSize: &contextSize},
	})
	*profile.ServerSettings.ContextSize = 4096
	if contextSize != 8192 {
		t.Fatal("profile copy shares requested server setting pointer")
	}
}

func TestPreviewExperimentProfileIsDeterministicAndPure(t *testing.T) {
	profile := ExperimentProfile{
		ID: "standard-sweep", SchemaVersion: ExperimentProfileSchemaVersion,
		Name: "standard sweep",
		Base: ExperimentSettings{
			Temperature: 0, TopP: 1, MaxOutput: 64, Repetitions: 1,
			CacheState: CacheUnknown, TimeBudgetSeconds: int(MaxRunDuration / time.Second),
			TokenBudget: MaxTotalTokenBudget, WorkloadMode: WorkloadStandard,
		},
		Axes: []ExperimentAxis{{Field: "top_p", Values: []string{"0.8", "1"}}},
	}
	first, err := PreviewExperimentProfile(profile)
	if err != nil {
		t.Fatal(err)
	}
	second, err := PreviewExperimentProfile(profile)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("identical profile produced different previews:\nfirst=%+v\nsecond=%+v", first, second)
	}
	if first.PlannedRuns != 2 || first.TotalPlannedRequests != 14 ||
		first.ReservedOutputTokens != 896 || first.TotalConfiguredTimeLimitSeconds != 600 {
		t.Fatalf("unexpected preview summary: %+v", first)
	}
	if first.EffectiveConfigurationState != "unknown_not_observed" {
		t.Fatalf("preview claimed effective state: %q", first.EffectiveConfigurationState)
	}
}

func TestPreviewExperimentProfileCartesianRequiresOptInAndExpandsBoundedly(t *testing.T) {
	profile := validStandardExperimentProfile()
	profile.Axes = []ExperimentAxis{
		{Field: "max_output_tokens", Values: []string{"32", "64"}},
		{Field: "cache_state", Values: []string{"unknown", "warm"}},
	}
	withoutOptIn, err := PreviewExperimentProfile(profile)
	if err != nil {
		t.Fatal(err)
	}
	if withoutOptIn.PlannedRuns != 4 || len(withoutOptIn.Rows[0].Assignments) != 1 {
		t.Fatalf("default expansion was not one-variable-at-a-time: %+v", withoutOptIn)
	}
	profile.CartesianOptIn = true
	withOptIn, err := PreviewExperimentProfile(profile)
	if err != nil {
		t.Fatal(err)
	}
	if withOptIn.PlannedRuns != 4 || len(withOptIn.Rows[0].Assignments) != 2 {
		t.Fatalf("Cartesian expansion mismatch: %+v", withOptIn)
	}
}

func TestPreviewExperimentProfileExplainsInvalidCombinations(t *testing.T) {
	profile := validStandardExperimentProfile()
	profile.Axes = []ExperimentAxis{{Field: "token_budget", Values: []string{"0", "1024"}}}
	preview, err := PreviewExperimentProfile(profile)
	if err != nil {
		t.Fatal(err)
	}
	if preview.PlannedRuns != 1 || len(preview.Excluded) != 1 ||
		preview.Excluded[0].Assignments[0].Value != "0" ||
		preview.Excluded[0].Reason == "" {
		t.Fatalf("invalid combination was not reported: %+v", preview)
	}
}

func TestPreviewExperimentProfileEnforcesCardinalityAndRequestLimits(t *testing.T) {
	profile := validStandardExperimentProfile()
	profile.Axes = []ExperimentAxis{
		{Field: "temperature", Values: []string{"0", "0.1", "0.2", "0.3", "0.4", "0.5", "0.6", "0.7"}},
		{Field: "top_p", Values: []string{"0.1", "0.2", "0.3", "0.4", "0.5", "0.6", "0.7", "0.8"}},
		{Field: "cache_state", Values: []string{"unknown", "warm", "cold"}},
	}
	if _, err := PreviewExperimentProfile(profile); err == nil {
		t.Fatal("oversized one-variable-at-a-time matrix was accepted")
	}

	profile = validStandardExperimentProfile()
	profile.Base.WorkloadMode = WorkloadStress
	profile.Base.Repetitions = StressRepetitions
	profile.Base.StressConsent = true
	profile.Axes = []ExperimentAxis{{Field: "streaming", Values: []string{"false", "true", "false", "true", "false"}}}
	if _, err := PreviewExperimentProfile(profile); err == nil {
		t.Fatal("matrix exceeding total request limit was accepted")
	}
}

func TestPreviewExperimentProfileRejectsInvalidDefinition(t *testing.T) {
	profile := validStandardExperimentProfile()
	profile.SchemaVersion++
	if _, err := PreviewExperimentProfile(profile); err == nil {
		t.Fatal("unsupported profile schema was accepted")
	}
	profile = validStandardExperimentProfile()
	profile.Axes = []ExperimentAxis{
		{Field: "top_p", Values: []string{"0.5"}},
		{Field: "top_p", Values: []string{"0.7"}},
	}
	if _, err := PreviewExperimentProfile(profile); err == nil {
		t.Fatal("duplicate axis was accepted")
	}
}

func TestPreviewExperimentProfileWithoutAxesPreviewsBaseRun(t *testing.T) {
	profile := validStandardExperimentProfile()
	profile.Axes = nil
	preview, err := PreviewExperimentProfile(profile)
	if err != nil {
		t.Fatal(err)
	}
	if preview.PlannedRuns != 1 || preview.Rows[0].TimeLimitSeconds != 300 {
		t.Fatalf("base-only preview mismatch: %+v", preview)
	}
}

func validStandardExperimentProfile() ExperimentProfile {
	return ExperimentProfile{
		ID: "test-profile", SchemaVersion: ExperimentProfileSchemaVersion,
		Name: "test profile",
		Base: ExperimentSettings{
			Temperature: 0, TopP: 1, MaxOutput: 64, Repetitions: 1,
			CacheState: CacheUnknown, TimeBudgetSeconds: int(MaxRunDuration / time.Second),
			TokenBudget: MaxTotalTokenBudget, WorkloadMode: WorkloadStandard,
		},
		Axes: []ExperimentAxis{{Field: "top_p", Values: []string{"1"}}},
	}
}
