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

package stormservice

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/stormservice/metrics"
)

const rolloutTestNamespace = "default"

var rollingUpdate = string(orchestrationv1alpha1.RollingUpdateStormServiceStrategyType)

func rolloutTestClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, orchestrationv1alpha1.AddToScheme(scheme))
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&orchestrationv1alpha1.StormService{}).
		WithObjects(objects...).
		Build()
}

func rolloutHistogram(t *testing.T, name string) *dto.Histogram {
	t.Helper()
	histogram, ok := metrics.StormServiceRolloutDuration.WithLabelValues(rolloutTestNamespace, name, rollingUpdate).(prometheus.Histogram)
	require.True(t, ok)
	var m dto.Metric
	require.NoError(t, histogram.Write(&m))
	return m.GetHistogram()
}

func readyStatus(conditions ...orchestrationv1alpha1.Condition) *orchestrationv1alpha1.StormServiceStatus {
	return &orchestrationv1alpha1.StormServiceStatus{Conditions: conditions}
}

func stormServiceNamed(name string, annotations map[string]string) *orchestrationv1alpha1.StormService {
	return &orchestrationv1alpha1.StormService{
		ObjectMeta: metav1.ObjectMeta{Namespace: rolloutTestNamespace, Name: name, Annotations: annotations},
	}
}

func persistedAnnotations(t *testing.T, c client.Client, name string) map[string]string {
	t.Helper()
	persisted := &orchestrationv1alpha1.StormService{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: rolloutTestNamespace, Name: name}, persisted))
	return persisted.Annotations
}

func TestTrackRolloutDurationObservesWhenReadyAgain(t *testing.T) {
	name := "ready-again"
	t.Cleanup(func() { metrics.ClearStormService(rolloutTestNamespace, name) })
	startedAt := time.Now().Add(-5 * time.Second).UTC()
	stormService := stormServiceNamed(name, map[string]string{
		RolloutStartedAtAnnotationKey: startedAt.Format(time.RFC3339),
		"keep":                        "me",
	})
	c := rolloutTestClient(t, stormService)
	r := &StormServiceReconciler{Client: c}

	checkpoint := readyStatus(condition(orchestrationv1alpha1.StormServiceProgressing, corev1.ConditionTrue, ""))
	require.NoError(t, r.trackRolloutDuration(context.Background(), stormService, checkpoint, true))

	assert.NotContains(t, stormService.Annotations, RolloutStartedAtAnnotationKey)
	assert.Equal(t, map[string]string{"keep": "me"}, persistedAnnotations(t, c, name))
	histogram := rolloutHistogram(t, name)
	assert.Equal(t, uint64(1), histogram.GetSampleCount())
	assert.GreaterOrEqual(t, histogram.GetSampleSum(), 4.0)
	assert.LessOrEqual(t, histogram.GetSampleSum(), time.Since(startedAt).Seconds()+1)
}

func TestTrackRolloutDurationStampsWhenReadyIsLost(t *testing.T) {
	name := "ready-lost"
	stormService := stormServiceNamed(name, nil)
	c := rolloutTestClient(t, stormService)
	r := &StormServiceReconciler{Client: c}

	before := time.Now().Add(-time.Second)
	checkpoint := readyStatus(condition(orchestrationv1alpha1.StormServiceReady, corev1.ConditionTrue, ""))
	require.NoError(t, r.trackRolloutDuration(context.Background(), stormService, checkpoint, false))

	stamp, ok := stormService.Annotations[RolloutStartedAtAnnotationKey]
	require.True(t, ok)
	parsed, err := time.Parse(time.RFC3339, stamp)
	require.NoError(t, err)
	assert.False(t, parsed.Before(before.Truncate(time.Second)))
	assert.Equal(t, stamp, persistedAnnotations(t, c, name)[RolloutStartedAtAnnotationKey])
}

func TestTrackRolloutDurationFindsReadyByType(t *testing.T) {
	name := "ready-not-first"
	stormService := stormServiceNamed(name, nil)
	r := &StormServiceReconciler{Client: rolloutTestClient(t, stormService)}

	// Ready is not the first condition: setGangSchedulingConditions and
	// SetStormServiceCondition keep other conditions next to it.
	checkpoint := readyStatus(
		condition(orchestrationv1alpha1.StormServiceGangSchedulingError, corev1.ConditionFalse, ""),
		condition(orchestrationv1alpha1.StormServiceReady, corev1.ConditionTrue, ""),
	)
	require.NoError(t, r.trackRolloutDuration(context.Background(), stormService, checkpoint, false))
	assert.Contains(t, stormService.Annotations, RolloutStartedAtAnnotationKey)
}

func TestTrackRolloutDurationKeepsTheFirstStamp(t *testing.T) {
	name := "ready-lost-retry"
	first := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	stormService := stormServiceNamed(name, map[string]string{RolloutStartedAtAnnotationKey: first})
	// Not registered with the client: a write would fail with NotFound.
	r := &StormServiceReconciler{Client: rolloutTestClient(t)}

	// A reconcile whose status write failed sees Ready in its checkpoint again.
	checkpoint := readyStatus(condition(orchestrationv1alpha1.StormServiceReady, corev1.ConditionTrue, ""))
	require.NoError(t, r.trackRolloutDuration(context.Background(), stormService, checkpoint, false))
	assert.Equal(t, first, stormService.Annotations[RolloutStartedAtAnnotationKey])
}

func TestTrackRolloutDurationIgnoresUnchangedReadiness(t *testing.T) {
	stormService := stormServiceNamed("unchanged", nil)
	// Not registered with the client: a write would fail with NotFound.
	r := &StormServiceReconciler{Client: rolloutTestClient(t)}

	ready := readyStatus(condition(orchestrationv1alpha1.StormServiceReady, corev1.ConditionTrue, ""))
	require.NoError(t, r.trackRolloutDuration(context.Background(), stormService, ready, true))
	notReady := readyStatus(condition(orchestrationv1alpha1.StormServiceReady, corev1.ConditionFalse, ""))
	require.NoError(t, r.trackRolloutDuration(context.Background(), stormService, notReady, false))
	assert.Empty(t, stormService.Annotations)
}

func TestTrackRolloutDurationSkipsTheFirstReady(t *testing.T) {
	name := "first-ready"
	t.Cleanup(func() { metrics.ClearStormService(rolloutTestNamespace, name) })
	stormService := stormServiceNamed(name, nil)
	r := &StormServiceReconciler{Client: rolloutTestClient(t, stormService)}

	require.NoError(t, r.trackRolloutDuration(context.Background(), stormService, readyStatus(), true))
	assert.Equal(t, uint64(0), rolloutHistogram(t, name).GetSampleCount())
	assert.NotContains(t, stormService.Annotations, RolloutStartedAtAnnotationKey)
}

func TestTrackRolloutDurationFailedWriteRecordsNothing(t *testing.T) {
	name := "write-fails"
	t.Cleanup(func() { metrics.ClearStormService(rolloutTestNamespace, name) })
	startedAt := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	stormService := stormServiceNamed(name, map[string]string{RolloutStartedAtAnnotationKey: startedAt})
	// Not registered with the client, so removing the stamp fails.
	r := &StormServiceReconciler{Client: rolloutTestClient(t)}

	checkpoint := readyStatus(condition(orchestrationv1alpha1.StormServiceProgressing, corev1.ConditionTrue, ""))
	require.Error(t, r.trackRolloutDuration(context.Background(), stormService, checkpoint, true))
	assert.Equal(t, uint64(0), rolloutHistogram(t, name).GetSampleCount())
	assert.Equal(t, startedAt, stormService.Annotations[RolloutStartedAtAnnotationKey])
}

func TestTrackRolloutDurationKeepsTheComputedStatus(t *testing.T) {
	name := "computed-status"
	persisted := stormServiceNamed(name, nil)
	c := rolloutTestClient(t, persisted)
	r := &StormServiceReconciler{Client: c}

	stormService := &orchestrationv1alpha1.StormService{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(persisted), stormService))
	resourceVersion := stormService.ResourceVersion
	// updateStatus has computed these but not written them yet.
	stormService.Status.Replicas = 3
	stormService.Status.ReadyReplicas = 1

	checkpoint := readyStatus(condition(orchestrationv1alpha1.StormServiceReady, corev1.ConditionTrue, ""))
	require.NoError(t, r.trackRolloutDuration(context.Background(), stormService, checkpoint, false))

	assert.Equal(t, int32(3), stormService.Status.Replicas)
	assert.Equal(t, int32(1), stormService.Status.ReadyReplicas)
	assert.NotEqual(t, resourceVersion, stormService.ResourceVersion, "the status write needs the patched resourceVersion")
}

func TestTrackRolloutDurationSurvivesARestart(t *testing.T) {
	name := "restart"
	t.Cleanup(func() { metrics.ClearStormService(rolloutTestNamespace, name) })
	startedAt := time.Now().Add(-30 * time.Second).UTC()
	persisted := stormServiceNamed(name, map[string]string{RolloutStartedAtAnnotationKey: startedAt.Format(time.RFC3339)})
	persisted.Status.Conditions = orchestrationv1alpha1.Conditions{
		condition(orchestrationv1alpha1.StormServiceProgressing, corev1.ConditionTrue, ""),
	}
	c := rolloutTestClient(t, persisted)

	// A new reconciler with nothing in memory reads the object back.
	r := &StormServiceReconciler{Client: c}
	stormService := &orchestrationv1alpha1.StormService{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(persisted), stormService))

	require.NoError(t, r.trackRolloutDuration(context.Background(), stormService, stormService.Status.DeepCopy(), true))
	histogram := rolloutHistogram(t, name)
	assert.Equal(t, uint64(1), histogram.GetSampleCount())
	assert.GreaterOrEqual(t, histogram.GetSampleSum(), 29.0)
}
