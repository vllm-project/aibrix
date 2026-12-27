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

package webhook

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"text/template"

	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"sigs.k8s.io/yaml"
)

const (
	kustomizeWebhookManifestPath = "../../config/webhook/manifests.yaml"
	helmWebhookTemplatePath      = "../../dist/chart/templates/webhook/webhooks.yaml"
)

type parsedWebhookConfigs struct {
	mutating   *admissionregistrationv1.MutatingWebhookConfiguration
	validating *admissionregistrationv1.ValidatingWebhookConfiguration
}

func renderHelmWebhookTemplate(t *testing.T, enable bool, namespace string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(helmWebhookTemplatePath))
	require.NoError(t, err)

	funcs := template.FuncMap{
		"include": func(name string, _ any) string {
			if name == "aibrix.labels" {
				return "app.kubernetes.io/name: aibrix"
			}
			return ""
		},
		"nindent": func(spaces int, s string) string {
			pad := strings.Repeat(" ", spaces)
			return "\n" + pad + strings.ReplaceAll(s, "\n", "\n"+pad)
		},
	}

	tmpl, err := template.New("webhooks.yaml").Funcs(funcs).Option("missingkey=error").Parse(string(raw))
	require.NoError(t, err)

	data := map[string]any{
		"Values": map[string]any{
			"webhook": map[string]any{
				"enable": enable,
			},
		},
		"Release": map[string]any{
			"Namespace": namespace,
		},
	}

	var rendered bytes.Buffer
	require.NoError(t, tmpl.Execute(&rendered, data))
	return rendered.String()
}

func parseWebhookConfigs(t *testing.T, manifestYAML string) parsedWebhookConfigs {
	t.Helper()
	var parsed parsedWebhookConfigs
	docs := regexp.MustCompile(`(?m)^---\s*$`).Split(manifestYAML, -1)
	for _, doc := range docs {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		var meta struct {
			Kind string `json:"kind"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(doc), &meta))
		switch meta.Kind {
		case "":
			continue
		case "MutatingWebhookConfiguration":
			require.Nil(t, parsed.mutating, "unexpected duplicate MutatingWebhookConfiguration")
			var cfg admissionregistrationv1.MutatingWebhookConfiguration
			require.NoError(t, yaml.Unmarshal([]byte(doc), &cfg))
			parsed.mutating = &cfg
		case "ValidatingWebhookConfiguration":
			require.Nil(t, parsed.validating, "unexpected duplicate ValidatingWebhookConfiguration")
			var cfg admissionregistrationv1.ValidatingWebhookConfiguration
			require.NoError(t, yaml.Unmarshal([]byte(doc), &cfg))
			parsed.validating = &cfg
		default:
			t.Fatalf("unexpected Kubernetes kind %q in webhook manifest", meta.Kind)
		}
	}
	return parsed
}

func TestWebhookManifestsParityWithHelmChart(t *testing.T) {
	kustomizeRaw, err := os.ReadFile(filepath.Clean(kustomizeWebhookManifestPath))
	require.NoError(t, err)
	kustomize := parseWebhookConfigs(t, string(kustomizeRaw))
	require.NotNil(t, kustomize.mutating, "Kustomize manifest must define MutatingWebhookConfiguration")
	require.NotNil(t, kustomize.validating, "Kustomize manifest must define ValidatingWebhookConfiguration")

	const testNamespace = "custom-aibrix-ns"
	helmRendered := renderHelmWebhookTemplate(t, true, testNamespace)
	helm := parseWebhookConfigs(t, helmRendered)
	require.NotNil(t, helm.mutating, "Helm template must render MutatingWebhookConfiguration when enabled")
	require.NotNil(t, helm.validating, "Helm template must render ValidatingWebhookConfiguration when enabled")

	// Fixed names must match pkg/cert/cert.go so the cert rotator injects CA bundles.
	require.Equal(t, "aibrix-mutating-webhook-configuration", helm.mutating.Name)
	require.Equal(t, "aibrix-validating-webhook-configuration", helm.validating.Name)

	t.Run("mutating webhooks", func(t *testing.T) {
		kustomizeByName := make(map[string]admissionregistrationv1.MutatingWebhook, len(kustomize.mutating.Webhooks))
		for _, wh := range kustomize.mutating.Webhooks {
			_, dup := kustomizeByName[wh.Name]
			require.False(t, dup, "duplicate Kustomize mutating webhook %q", wh.Name)
			kustomizeByName[wh.Name] = wh
		}

		helmByName := make(map[string]admissionregistrationv1.MutatingWebhook, len(helm.mutating.Webhooks))
		for _, wh := range helm.mutating.Webhooks {
			_, dup := helmByName[wh.Name]
			require.False(t, dup, "duplicate Helm mutating webhook %q", wh.Name)
			helmByName[wh.Name] = wh
		}

		for name, want := range kustomizeByName {
			got, ok := helmByName[name]
			require.True(t, ok, "mutating webhook %q present in %s is missing from %s",
				name, kustomizeWebhookManifestPath, helmWebhookTemplatePath)
			require.NotNil(t, want.ClientConfig.Service)
			require.NotNil(t, got.ClientConfig.Service)
			require.Equal(t, "aibrix-webhook-service", got.ClientConfig.Service.Name, "webhook %s", name)
			require.Equal(t, testNamespace, got.ClientConfig.Service.Namespace, "webhook %s", name)
			require.Equal(t, want.ClientConfig.Service.Path, got.ClientConfig.Service.Path, "webhook %s path", name)
			require.Equal(t, want.FailurePolicy, got.FailurePolicy, "webhook %s failurePolicy", name)
			require.Equal(t, want.SideEffects, got.SideEffects, "webhook %s sideEffects", name)
			require.Equal(t, want.TimeoutSeconds, got.TimeoutSeconds, "webhook %s timeoutSeconds", name)
			require.Equal(t, want.AdmissionReviewVersions, got.AdmissionReviewVersions,
				"webhook %s admissionReviewVersions", name)
			require.Equal(t, want.Rules, got.Rules, "webhook %s rules", name)
			require.Equal(t, want.MatchPolicy, got.MatchPolicy, "webhook %s matchPolicy", name)
			require.Equal(t, want.ReinvocationPolicy, got.ReinvocationPolicy, "webhook %s reinvocationPolicy", name)
			require.Equal(t, want.NamespaceSelector, got.NamespaceSelector, "webhook %s namespaceSelector", name)
			require.Equal(t, want.ObjectSelector, got.ObjectSelector, "webhook %s objectSelector", name)
		}

		for name := range helmByName {
			_, ok := kustomizeByName[name]
			require.True(t, ok, "mutating webhook %q present in %s is missing from %s",
				name, helmWebhookTemplatePath, kustomizeWebhookManifestPath)
		}
	})

	t.Run("validating webhooks", func(t *testing.T) {
		kustomizeByName := make(map[string]admissionregistrationv1.ValidatingWebhook, len(kustomize.validating.Webhooks))
		for _, wh := range kustomize.validating.Webhooks {
			_, dup := kustomizeByName[wh.Name]
			require.False(t, dup, "duplicate Kustomize validating webhook %q", wh.Name)
			kustomizeByName[wh.Name] = wh
		}

		helmByName := make(map[string]admissionregistrationv1.ValidatingWebhook, len(helm.validating.Webhooks))
		for _, wh := range helm.validating.Webhooks {
			_, dup := helmByName[wh.Name]
			require.False(t, dup, "duplicate Helm validating webhook %q", wh.Name)
			helmByName[wh.Name] = wh
		}

		for name, want := range kustomizeByName {
			got, ok := helmByName[name]
			require.True(t, ok, "validating webhook %q present in %s is missing from %s",
				name, kustomizeWebhookManifestPath, helmWebhookTemplatePath)
			require.NotNil(t, want.ClientConfig.Service)
			require.NotNil(t, got.ClientConfig.Service)
			require.Equal(t, "aibrix-webhook-service", got.ClientConfig.Service.Name, "webhook %s", name)
			require.Equal(t, testNamespace, got.ClientConfig.Service.Namespace, "webhook %s", name)
			require.Equal(t, want.ClientConfig.Service.Path, got.ClientConfig.Service.Path, "webhook %s path", name)
			require.Equal(t, want.FailurePolicy, got.FailurePolicy, "webhook %s failurePolicy", name)
			require.Equal(t, want.SideEffects, got.SideEffects, "webhook %s sideEffects", name)
			require.Equal(t, want.TimeoutSeconds, got.TimeoutSeconds, "webhook %s timeoutSeconds", name)
			require.Equal(t, want.AdmissionReviewVersions, got.AdmissionReviewVersions,
				"webhook %s admissionReviewVersions", name)
			require.Equal(t, want.Rules, got.Rules, "webhook %s rules", name)
			require.Equal(t, want.MatchPolicy, got.MatchPolicy, "webhook %s matchPolicy", name)
			require.Equal(t, want.NamespaceSelector, got.NamespaceSelector, "webhook %s namespaceSelector", name)
			require.Equal(t, want.ObjectSelector, got.ObjectSelector, "webhook %s objectSelector", name)
		}

		for name := range helmByName {
			_, ok := kustomizeByName[name]
			require.True(t, ok, "validating webhook %q present in %s is missing from %s",
				name, helmWebhookTemplatePath, kustomizeWebhookManifestPath)
		}
	})

	t.Run("disabled webhook template renders empty", func(t *testing.T) {
		disabled := renderHelmWebhookTemplate(t, false, testNamespace)
		require.Empty(t, strings.TrimSpace(disabled))
	})
}
