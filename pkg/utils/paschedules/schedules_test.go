/*
Copyright 2026 The Aibrix Team.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package paschedules

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscalingv1alpha1 "github.com/vllm-project/aibrix/api/autoscaling/v1alpha1"
	"k8s.io/utils/ptr"
)

func TestResolveScheduledBounds(t *testing.T) {
	pa := scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{{
		Name:        "business-hours",
		Timezone:    "Asia/Shanghai",
		DaysOfWeek:  []string{"mon", "TUE", "Wed"},
		StartTime:   "09:00",
		EndTime:     "18:00",
		MinReplicas: ptr.To[int32](3),
		MaxReplicas: ptr.To[int32](12),
	}})

	bounds, err := Resolve(pa, mustTime("2026-08-03T02:00:00Z"))
	require.NoError(t, err)
	assert.Equal(t, Bounds{MinReplicas: 3, MaxReplicas: 12, ActiveSchedule: "business-hours", ActiveScheduleHasMinReplicas: true}, bounds)

	bounds, err = Resolve(pa, mustTime("2026-08-03T10:00:00Z"))
	require.NoError(t, err)
	assert.Equal(t, Bounds{MinReplicas: 1, MaxReplicas: 10}, bounds)
}

func TestResolveUsesUTCAndEveryDayDefaults(t *testing.T) {
	pa := scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{{
		Name:        "utc-window",
		StartTime:   "09:00",
		EndTime:     "10:00",
		MinReplicas: ptr.To[int32](2),
	}})

	bounds, err := Resolve(pa, mustTime("2026-08-08T09:30:00Z"))
	require.NoError(t, err)
	assert.Equal(t, Bounds{MinReplicas: 2, MaxReplicas: 10, ActiveSchedule: "utc-window", ActiveScheduleHasMinReplicas: true}, bounds)
}

func TestResolveUsesHalfOpenWindow(t *testing.T) {
	pa := scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{{
		Name:        "half-open",
		StartTime:   "09:00",
		EndTime:     "10:00",
		MinReplicas: ptr.To[int32](2),
	}})

	bounds, err := Resolve(pa, mustTime("2026-08-08T09:00:00Z"))
	require.NoError(t, err)
	assert.Equal(t, "half-open", bounds.ActiveSchedule)

	bounds, err = Resolve(pa, mustTime("2026-08-08T10:00:00Z"))
	require.NoError(t, err)
	assert.Empty(t, bounds.ActiveSchedule)
	assert.Equal(t, int32(1), bounds.MinReplicas)
}

func TestValidateSchedules(t *testing.T) {
	tests := []struct {
		name    string
		pa      *autoscalingv1alpha1.PodAutoscaler
		wantErr string
	}{
		{
			name: "omitted schedules are valid",
			pa: &autoscalingv1alpha1.PodAutoscaler{Spec: autoscalingv1alpha1.PodAutoscalerSpec{
				MaxReplicas: 10,
			}},
		},
		{
			name: "empty schedules are invalid",
			pa: &autoscalingv1alpha1.PodAutoscaler{Spec: autoscalingv1alpha1.PodAutoscalerSpec{
				MaxReplicas: 10,
				Schedules:   []autoscalingv1alpha1.PodAutoscalerSchedule{},
			}},
			wantErr: "must not be empty",
		},
		{
			name:    "non zero padded start time is invalid",
			pa:      scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{validSchedule("bad-time", "9:00", "18:00")}),
			wantErr: "startTime",
		},
		{
			name:    "seconds in end time are invalid",
			pa:      scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{validSchedule("bad-time", "09:00", "18:00:00")}),
			wantErr: "endTime",
		},
		{
			name:    "cross midnight is invalid",
			pa:      scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{validSchedule("overnight", "18:00", "09:00")}),
			wantErr: "startTime must be earlier than endTime",
		},
		{
			name: "empty daysOfWeek is invalid",
			pa: scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{{
				Name:        "empty-days",
				DaysOfWeek:  []string{},
				StartTime:   "09:00",
				EndTime:     "18:00",
				MinReplicas: ptr.To[int32](2),
			}}),
			wantErr: "daysOfWeek must not be empty",
		},
		{
			name: "full weekday names are invalid",
			pa: scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{{
				Name:        "full-days",
				DaysOfWeek:  []string{"Monday"},
				StartTime:   "09:00",
				EndTime:     "18:00",
				MinReplicas: ptr.To[int32](2),
			}}),
			wantErr: "unsupported weekday",
		},
		{
			name: "marker only schedules are invalid",
			pa: scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{{
				Name:      "marker",
				StartTime: "09:00",
				EndTime:   "18:00",
			}}),
			wantErr: "at least one",
		},
		{
			name:    "duplicate names are invalid",
			pa:      scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{validSchedule("same", "09:00", "10:00"), validSchedule("same", "10:00", "11:00")}),
			wantErr: "duplicate",
		},
		{
			name:    "overlapping schedules are invalid",
			pa:      scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{validSchedule("one", "09:00", "11:00"), validSchedule("two", "10:00", "12:00")}),
			wantErr: "overlaps",
		},
		{
			name:    "adjacent schedules are valid",
			pa:      scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{validSchedule("one", "09:00", "10:00"), validSchedule("two", "10:00", "11:00")}),
			wantErr: "",
		},
		{
			name: "mixed timezones are invalid",
			pa: scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{
				{
					Name:        "utc",
					Timezone:    "UTC",
					StartTime:   "09:00",
					EndTime:     "10:00",
					MinReplicas: ptr.To[int32](2),
				},
				{
					Name:        "los-angeles",
					Timezone:    "America/Los_Angeles",
					StartTime:   "02:30",
					EndTime:     "03:30",
					MinReplicas: ptr.To[int32](3),
				},
			}),
			wantErr: "mixed timezone",
		},
		{
			name: "effective min greater than max is invalid",
			pa: scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{{
				Name:        "bad-bounds",
				StartTime:   "09:00",
				EndTime:     "18:00",
				MinReplicas: ptr.To[int32](11),
			}}),
			wantErr: "greater than",
		},
		{
			name: "invalid schedule name is invalid",
			pa: scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{{
				Name:        "Bad_Name",
				StartTime:   "09:00",
				EndTime:     "18:00",
				MinReplicas: ptr.To[int32](2),
			}}),
			wantErr: "DNS label",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := Validate(tt.pa)
			if tt.wantErr == "" {
				require.Empty(t, errs)
				return
			}
			require.NotEmpty(t, errs)
			assert.Contains(t, errs[0].Error(), tt.wantErr)
		})
	}
}

func TestNextTransition(t *testing.T) {
	pa := scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{{
		Name:        "business-hours",
		StartTime:   "09:00",
		EndTime:     "18:00",
		MinReplicas: ptr.To[int32](2),
	}})

	next, ok, err := NextTransition(pa, mustTime("2026-08-08T08:30:00Z"))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 30*time.Minute, next)

	next, ok, err = NextTransition(pa, mustTime("2026-08-08T09:30:00Z"))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 8*time.Hour+30*time.Minute, next)
}

func TestNextTransitionAcrossDaylightSavingChanges(t *testing.T) {
	pa := scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{{
		Name:        "morning",
		Timezone:    "America/New_York",
		DaysOfWeek:  []string{"Sun"},
		StartTime:   "09:00",
		EndTime:     "10:00",
		MinReplicas: ptr.To[int32](2),
	}})
	tests := []struct {
		name string
		now  string
		next string
	}{
		{"spring start", "2026-03-08T12:30:00Z", "2026-03-08T13:00:00Z"},
		{"spring end", "2026-03-08T13:30:00Z", "2026-03-08T14:00:00Z"},
		{"autumn start", "2026-11-01T12:30:00Z", "2026-11-01T14:00:00Z"},
		{"autumn end", "2026-11-01T14:30:00Z", "2026-11-01T15:00:00Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := mustTime(tt.now)
			next, ok, err := NextTransition(pa, now)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, mustTime(tt.next), now.Add(next))

			before, err := Resolve(pa, now.Add(next-time.Second))
			require.NoError(t, err)
			after, err := Resolve(pa, now.Add(next))
			require.NoError(t, err)
			assert.NotEqual(t, before.ActiveSchedule, after.ActiveSchedule)
		})
	}
}

func TestNextTransitionAcrossMidnightDaylightSavingChange(t *testing.T) {
	pa := scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{{
		Name:        "morning",
		Timezone:    "America/Santiago",
		DaysOfWeek:  []string{"Sun"},
		StartTime:   "09:00",
		EndTime:     "10:00",
		MinReplicas: ptr.To[int32](2),
	}})
	tests := []struct {
		name string
		now  string
		next string
	}{
		{"after transition day window", "2026-09-06T13:30:00Z", "2026-09-13T12:00:00Z"},
		{"before midnight transition", "2026-09-05T04:30:00Z", "2026-09-06T12:00:00Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := mustTime(tt.now)
			next, ok, err := NextTransition(pa, now)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, mustTime(tt.next), now.Add(next))

			before, err := Resolve(pa, now.Add(next-time.Second))
			require.NoError(t, err)
			after, err := Resolve(pa, now.Add(next))
			require.NoError(t, err)
			assert.Empty(t, before.ActiveSchedule)
			assert.Equal(t, "morning", after.ActiveSchedule)
		})
	}
}

func TestEndTime2400(t *testing.T) {
	pa := scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{{
		Name:        "late",
		StartTime:   "22:00",
		EndTime:     "24:00",
		MinReplicas: ptr.To[int32](2),
	}})
	require.Empty(t, Validate(pa))

	bounds, err := Resolve(pa, mustTime("2026-08-08T23:59:30Z"))
	require.NoError(t, err)
	assert.Equal(t, "late", bounds.ActiveSchedule)
	bounds, err = Resolve(pa, mustTime("2026-08-09T00:00:00Z"))
	require.NoError(t, err)
	assert.Empty(t, bounds.ActiveSchedule)

	now := mustTime("2026-08-08T23:59:30Z")
	next, ok, err := NextTransition(pa, now)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, mustTime("2026-08-09T00:00:00Z"), now.Add(next))
}

func TestEndTime2400AdjacentOvernightWindows(t *testing.T) {
	pa := scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{
		validSchedule("evening", "22:00", "24:00"),
		validSchedule("early", "00:00", "06:00"),
	})
	require.Empty(t, Validate(pa))

	for _, at := range []string{"2026-08-08T23:59:30Z", "2026-08-09T00:00:00Z", "2026-08-09T05:59:59Z"} {
		bounds, err := Resolve(pa, mustTime(at))
		require.NoError(t, err)
		assert.NotEmpty(t, bounds.ActiveSchedule, at)
	}
	bounds, err := Resolve(pa, mustTime("2026-08-09T06:00:00Z"))
	require.NoError(t, err)
	assert.Empty(t, bounds.ActiveSchedule)
}

func TestEndTime2400AllDay(t *testing.T) {
	pa := scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{validSchedule("all-day", "00:00", "24:00")})
	require.Empty(t, Validate(pa))
	for _, at := range []string{"2026-08-08T00:00:00Z", "2026-08-08T12:00:00Z", "2026-08-08T23:59:59Z"} {
		bounds, err := Resolve(pa, mustTime(at))
		require.NoError(t, err)
		assert.Equal(t, "all-day", bounds.ActiveSchedule, at)
	}
}

func TestEndTime2400RejectsInvalid(t *testing.T) {
	for _, end := range []string{"24:01", "25:00"} {
		errs := Validate(scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{validSchedule("bad", "09:00", end)}))
		require.NotEmpty(t, errs, end)
	}
	errs := Validate(scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{validSchedule("bad", "24:00", "24:00")}))
	require.NotEmpty(t, errs)
}

// Santiago skips 2026-09-06 00:00 (clock jumps from Sat 23:59:59 to Sun 01:00),
// so a Saturday 22:00-24:00 window must end at that jump, not next Saturday.
func TestNextTransition2400AcrossMidnightDaylightSavingChange(t *testing.T) {
	pa := scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{{
		Name:        "saturday-night",
		Timezone:    "America/Santiago",
		DaysOfWeek:  []string{"Sat"},
		StartTime:   "22:00",
		EndTime:     "24:00",
		MinReplicas: ptr.To[int32](2),
	}})
	// Sat 2026-09-05 23:30 -04:00 is 03:30Z; Sun 01:00 -03:00 is 04:00Z.
	now := mustTime("2026-09-06T03:30:00Z")
	next, ok, err := NextTransition(pa, now)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, mustTime("2026-09-06T04:00:00Z"), now.Add(next))

	before, err := Resolve(pa, now.Add(next-time.Second))
	require.NoError(t, err)
	after, err := Resolve(pa, now.Add(next))
	require.NoError(t, err)
	assert.Equal(t, "saturday-night", before.ActiveSchedule)
	assert.Empty(t, after.ActiveSchedule)
}

func TestNextTransitionDuringDSTGapsAndRepeatedHours(t *testing.T) {
	tests := []struct {
		name         string
		schedule     autoscalingv1alpha1.PodAutoscalerSchedule
		now          string
		wantNext     string
		wantActiveAt string
	}{
		{
			name: "fall-back second occurrence start",
			schedule: autoscalingv1alpha1.PodAutoscalerSchedule{
				Name:        "warm",
				Timezone:    "America/New_York",
				StartTime:   "01:15",
				EndTime:     "01:45",
				MinReplicas: ptr.To[int32](3),
			},
			// 2026-11-01T06:10:00Z is the second 01:10 (EST, -05:00); next start is 01:15 EST.
			now:          "2026-11-01T06:10:00Z",
			wantNext:     "2026-11-01T06:15:00Z",
			wantActiveAt: "warm",
		},
		{
			name: "fall-back between first end and second start",
			schedule: autoscalingv1alpha1.PodAutoscalerSchedule{
				Name:        "warm",
				Timezone:    "America/New_York",
				StartTime:   "01:15",
				EndTime:     "01:45",
				MinReplicas: ptr.To[int32](3),
			},
			// 2026-11-01T05:50:00Z is 01:50 EDT (-04:00); second 01:15 EST is 25m later.
			now:          "2026-11-01T05:50:00Z",
			wantNext:     "2026-11-01T06:15:00Z",
			wantActiveAt: "warm",
		},
		{
			name: "fall-back exits active window on clock jump back",
			schedule: autoscalingv1alpha1.PodAutoscalerSchedule{
				Name:        "warm",
				Timezone:    "America/New_York",
				StartTime:   "01:15",
				EndTime:     "02:30",
				MinReplicas: ptr.To[int32](3),
			},
			// 01:30 EDT is active; clock falls back from 01:59:59 EDT to 01:00 EST (inactive).
			now:          "2026-11-01T05:30:00Z",
			wantNext:     "2026-11-01T06:00:00Z",
			wantActiveAt: "",
		},
		{
			name: "spring-forward gap enters window at jump",
			schedule: autoscalingv1alpha1.PodAutoscalerSchedule{
				Name:        "warm",
				Timezone:    "America/New_York",
				StartTime:   "02:30",
				EndTime:     "04:00",
				MinReplicas: ptr.To[int32](3),
			},
			// 01:59 EST jumps directly to 03:00 EDT, already inside 02:30-04:00.
			now:          "2026-03-08T06:59:00Z",
			wantNext:     "2026-03-08T07:00:00Z",
			wantActiveAt: "warm",
		},
		{
			name: "spring-forward window entirely inside gap is skipped",
			schedule: autoscalingv1alpha1.PodAutoscalerSchedule{
				Name:        "gap-only",
				Timezone:    "America/New_York",
				StartTime:   "02:15",
				EndTime:     "02:45",
				MinReplicas: ptr.To[int32](3),
			},
			// 2026-03-08 skips 02:00-02:59 entirely, so next activation is 2026-03-09 02:15 EDT.
			now:          "2026-03-08T06:59:00Z",
			wantNext:     "2026-03-09T06:15:00Z",
			wantActiveAt: "gap-only",
		},
		{
			name: "control next day after fall-back",
			schedule: autoscalingv1alpha1.PodAutoscalerSchedule{
				Name:        "warm",
				Timezone:    "America/New_York",
				StartTime:   "01:15",
				EndTime:     "01:45",
				MinReplicas: ptr.To[int32](3),
			},
			now:          "2026-11-02T06:10:00Z",
			wantNext:     "2026-11-02T06:15:00Z",
			wantActiveAt: "warm",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pa := scheduledPA([]autoscalingv1alpha1.PodAutoscalerSchedule{tt.schedule})
			now := mustTime(tt.now)
			next, ok, err := NextTransition(pa, now)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, mustTime(tt.wantNext), now.Add(next))

			before, err := Resolve(pa, now.Add(next-time.Second))
			require.NoError(t, err)
			after, err := Resolve(pa, now.Add(next))
			require.NoError(t, err)
			assert.NotEqual(t, before.ActiveSchedule, after.ActiveSchedule)
			assert.Equal(t, tt.wantActiveAt, after.ActiveSchedule)
		})
	}
}

func scheduledPA(schedules []autoscalingv1alpha1.PodAutoscalerSchedule) *autoscalingv1alpha1.PodAutoscaler {
	return &autoscalingv1alpha1.PodAutoscaler{
		Spec: autoscalingv1alpha1.PodAutoscalerSpec{
			MinReplicas: ptr.To[int32](1),
			MaxReplicas: 10,
			Schedules:   schedules,
		},
	}
}

func validSchedule(name, start, end string) autoscalingv1alpha1.PodAutoscalerSchedule {
	return autoscalingv1alpha1.PodAutoscalerSchedule{
		Name:        name,
		StartTime:   start,
		EndTime:     end,
		MinReplicas: ptr.To[int32](2),
	}
}

func mustTime(value string) time.Time {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		panic(err)
	}
	return t
}
