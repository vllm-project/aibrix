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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	modelclaimcontroller "github.com/vllm-project/aibrix/pkg/controller/modelclaim"
	framework "github.com/vllm-project/aibrix/test/e2e/framework"
)

// pollInterval is how often these tests check a condition they wait for.
const pollInterval = 200 * time.Millisecond

var e2eConfig = framework.LoadConfig()

var (
	gatewayURL       = e2eConfig.GatewayURL
	apiKey           = e2eConfig.APIKey
	initializeClient = framework.InitializeClient
)

// controllerRequeueDuration is the requeue duration of the deployed ModelClaim
// controller: its --model-claim-requeue-duration flag when positive, or the
// default, as the controller itself falls back. It reads the flag as one arg
// with "=" or as two args, and fails on any other arg that names it.
func controllerRequeueDuration(t *testing.T, ctx context.Context, client kubernetes.Interface) time.Duration {
	t.Helper()
	deployment, err := client.AppsV1().Deployments("aibrix-system").Get(
		ctx, "aibrix-controller-manager", metav1.GetOptions{},
	)
	require.NoError(t, err)
	const flagName = "model-claim-requeue-duration"
	for _, container := range deployment.Spec.Template.Spec.Containers {
		for i, arg := range container.Args {
			name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
			if name != flagName || !strings.HasPrefix(arg, "-") {
				require.NotContains(t, arg, flagName, "cannot read the requeue duration from this arg")
				continue
			}
			if !hasValue {
				require.Less(t, i+1, len(container.Args), "--%s has no value", flagName)
				value = container.Args[i+1]
			}
			duration, err := time.ParseDuration(value)
			require.NoError(t, err)
			if duration <= 0 {
				return modelclaimcontroller.DefaultRequeueDuration
			}
			return duration
		}
	}
	return modelclaimcontroller.DefaultRequeueDuration
}
