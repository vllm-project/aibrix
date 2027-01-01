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

package envoycontract

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway"
)

// TestGatewayPluginManifest_SharedRouteServesAudioVoices: /v1/audio/voices has to match a reserved
// route before ext_proc can read its model. Its sub-resource, /v1/audio/voices/{name}, rides the
// same PathPrefix, which Envoy Gateway applies on path segment boundaries.
func TestGatewayPluginManifest_SharedRouteServesAudioVoices(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)

	assert.Contains(t, manifest.pathMatches(t, "reserved-router"), manifestPathMatch{Type: "PathPrefix", Value: gateway.PathAudioVoices})
}

// TestGeneratedXDS_AudioVoicesStayOnTheSharedFilter: the voice responses are small JSON bodies the
// gateway does not rewrite, so they take the shared, streamed ext_proc filter in both phases, and
// the pinned phase has to land on the original-destination cluster for the chosen pod.
func TestGeneratedXDS_AudioVoicesStayOnTheSharedFilter(t *testing.T) {
	xds := loadGeneratedXDS(t)

	for _, path := range []string{gateway.PathAudioVoices, gateway.PathAudioVoices + "/narrator"} {
		initial, filter := xds.resolve(t, path, false)
		assert.Contains(t, initial.Name, "httproute/aibrix-system/aibrix-reserved-router/", "path %s should enter through the shared route", path)
		assert.Contains(t, filter.Name, "gateway-plugins-extension-policy", "path %s", path)
		assert.NotContains(t, filter.Name, "videos", "path %s", path)

		pinned, filter := xds.resolve(t, path, true)
		assert.Equal(t, "original_route", pinned.Name, "path %s", path)
		assert.Equal(t, "original_destination_cluster", pinned.Route.Cluster, "path %s", path)
		assert.Contains(t, filter.Name, "gateway-plugins-extension-policy", "path %s", path)
		assert.Equal(t, "STREAMED", filter.TypedConfig.ProcessingMode.ResponseBodyMode, "path %s", path)
	}
}
