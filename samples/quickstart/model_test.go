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

package quickstart

import (
	"bytes"
	"io"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/vllm-project/aibrix/pkg/constants"
)

func TestQuickstartModel(t *testing.T) {
	raw, err := os.ReadFile("model.yaml")
	require.NoError(t, err)

	var deployment appsv1.Deployment
	var service corev1.Service
	decoder := yaml.NewYAMLToJSONDecoder(bytes.NewReader(raw))
	for {
		var obj unstructured.Unstructured
		err := decoder.Decode(&obj.Object)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		switch obj.GetKind() {
		case "Deployment":
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &deployment))
		case "Service":
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &service))
		}
	}

	// The default route uses the model label as its backend Service name.
	require.NotEmpty(t, service.Name, "model.yaml must include a named Service")
	require.Equal(t, service.Namespace, deployment.Namespace)
	require.Equal(t, service.Name, deployment.Labels[constants.ModelLabelName])
	require.Equal(t, service.Name, service.Spec.Selector[constants.ModelLabelName])
	pod := deployment.Spec.Template
	require.Subset(t, pod.Labels, service.Spec.Selector, "Service must select the model pods")

	require.NotEmpty(t, pod.Spec.Containers)
	engine := pod.Spec.Containers[0]
	command := slices.Concat(engine.Command, engine.Args)
	served := slices.Index(command, "--served-model-name")
	require.NotEqual(t, -1, served, "missing --served-model-name")
	require.Greater(t, len(command), served+1, "missing --served-model-name value")
	require.Equal(t, service.Name, command[served+1])
}
