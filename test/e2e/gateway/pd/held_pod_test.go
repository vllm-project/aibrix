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

package e2e

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
)

// heldPodFinalizer is the finalizer a test puts on a pod it is about to delete, so the pod stays
// in the API, terminating, until the test lets it go.
const heldPodFinalizer = "e2e.aibrix.ai/hold-deleted-pod"

// holdPodForDeletion adds heldPodFinalizer to the named pod and returns the function that takes it
// off again. Call it before deleting the pod.
//
// A pod with a finalizer is not removed when it is deleted: the kubelet stops its containers after
// the grace period, and the gateway stops routing to it, but its object stays in the API. The PD
// roles are stateful, so the pod's name is the same for its replacement, and the StormService
// cannot create the replacement until the object is gone. The deleted pod's name therefore cannot
// belong to a healthy pod while the test checks where requests go, however short the grace period
// is. Release the pod when those checks are done and before waiting for the replacement.
//
// The returned function is safe to call more than once. A call is also registered with t.Cleanup,
// so a test that fails early still lets the pod go; it runs after the cleanups the test registers
// later, which is why a test calls the function itself first.
func holdPodForDeletion(t *testing.T, client kubernetes.Interface, namespace, name string) (release func()) {
	t.Helper()
	require.NoError(t, patchHeldPodFinalizer(context.Background(), client, namespace, name, true),
		"hold pod %s with finalizer %s", name, heldPodFinalizer)

	var once sync.Once
	release = func() {
		once.Do(func() {
			err := patchHeldPodFinalizer(context.Background(), client, namespace, name, false)
			if err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("release held pod %s: %v", name, err)
			}
		})
	}
	t.Cleanup(release)
	return release
}

// patchHeldPodFinalizer adds or removes heldPodFinalizer with a strategic merge patch. The patch
// touches only that one entry, so it leaves any other finalizer in place and, having no resource
// version to match, does not conflict with the kubelet's status updates on a terminating pod.
func patchHeldPodFinalizer(ctx context.Context, client kubernetes.Interface, namespace, name string, hold bool) error {
	patch := fmt.Sprintf(`{"metadata":{"finalizers":[%q]}}`, heldPodFinalizer)
	if !hold {
		patch = fmt.Sprintf(`{"metadata":{"$deleteFromPrimitiveList/finalizers":[%q]}}`, heldPodFinalizer)
	}
	_, err := client.CoreV1().Pods(namespace).Patch(ctx, name, types.StrategicMergePatchType,
		[]byte(patch), metav1.PatchOptions{})
	return err
}

func TestHoldPodForDeletionAddsAndRemovesOnlyItsOwnFinalizer(t *testing.T) {
	const namespace, name = "default", "pod-a"
	other := "example.com/keep"
	client := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Finalizers: []string{other}},
	})
	finalizers := func() []string {
		pod, err := client.CoreV1().Pods(namespace).Get(context.Background(), name, metav1.GetOptions{})
		require.NoError(t, err)
		return pod.Finalizers
	}

	release := holdPodForDeletion(t, client, namespace, name)
	assert.ElementsMatch(t, []string{other, heldPodFinalizer}, finalizers(), "the hold adds its finalizer")

	// Holding again must not duplicate the entry, so a retry of the patch is harmless.
	require.NoError(t, patchHeldPodFinalizer(context.Background(), client, namespace, name, true))
	assert.ElementsMatch(t, []string{other, heldPodFinalizer}, finalizers(), "no duplicate entry")

	release()
	assert.Equal(t, []string{other}, finalizers(), "the release takes off its own finalizer and keeps the other")

	release() // idempotent
	assert.Equal(t, []string{other}, finalizers())
}

func TestHeldPodReleaseToleratesAPodThatIsAlreadyGone(t *testing.T) {
	const namespace, name = "default", "pod-b"
	client := fake.NewSimpleClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})

	release := holdPodForDeletion(t, client, namespace, name)
	require.NoError(t, client.CoreV1().Pods(namespace).Delete(context.Background(), name, metav1.DeleteOptions{}))

	// The pod object is gone, as when the replacement was created some other way: releasing must
	// not report an error, or the cleanup would fail a test that passed.
	release()

	err := patchHeldPodFinalizer(context.Background(), client, namespace, name, false)
	assert.True(t, apierrors.IsNotFound(err), "patching a missing pod reports NotFound, which release ignores: %v", err)
}
