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
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// The metadata service refuses runtimes that start workloads only on requests
// that carry this header (PUBLIC_GATEWAY_HEADER in python/aibrix). A public batch
// route that does not set it, or lets the client's value through, silently
// removes that check. The Helm chart is covered by gateway_batch_route_test.yaml.
const publicGatewayHeader = "x-aibrix-public-gateway"

func TestBatchRouteMarksPublicRequests_Manifest(t *testing.T) {
	raw, err := os.ReadFile(gatewayPluginManifestPath)
	require.NoError(t, err)

	found := false
	for _, doc := range regexp.MustCompile(`(?m)^---\s*$`).Split(string(raw), -1) {
		var route struct {
			Kind string `json:"kind"`
			Spec struct {
				Rules []struct {
					Matches []manifestRouteMatch `json:"matches"`
					Filters []struct {
						RequestHeaderModifier struct {
							Set []struct{ Name, Value string } `json:"set"`
						} `json:"requestHeaderModifier"`
					} `json:"filters"`
				} `json:"rules"`
			} `json:"spec"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(doc), &route))
		if route.Kind != "HTTPRoute" {
			continue
		}
		for _, rule := range route.Spec.Rules {
			for _, match := range rule.Matches {
				if match.Path == nil || match.Path.Value != "/v1/batches" {
					continue
				}
				found = true
				require.Len(t, rule.Filters, 1)
				assert.Equal(t, []struct{ Name, Value string }{{publicGatewayHeader, "true"}},
					rule.Filters[0].RequestHeaderModifier.Set)
			}
		}
	}
	assert.True(t, found, "no /v1/batches route in %s", gatewayPluginManifestPath)
}

func TestBatchRouteMarksPublicRequests_EnvoyConfig(t *testing.T) {
	// Not every static config exposes /v1/batches (the local dev config does
	// not), so the marker is asserted per route where it appears and `found`
	// guards against the route being dropped from every config, which would
	// otherwise let this test pass without checking anything.
	found := false
	for _, path := range envoyConfigPaths {
		for _, r := range loadEnvoyRoutes(t, path) {
			if r.Match.Prefix != "/v1/batches" {
				continue
			}
			found = true
			require.Len(t, r.RequestHeadersToAdd, 1, "%s: /v1/batches route must add one header", path)
			added := r.RequestHeadersToAdd[0]
			assert.Equal(t, publicGatewayHeader, added.Header.Key, path)
			assert.Equal(t, "true", added.Header.Value, path)
			assert.Equal(t, "OVERWRITE_IF_EXISTS_OR_ADD", added.AppendAction, path)
		}
	}
	assert.True(t, found, "no /v1/batches route found in any of %v", envoyConfigPaths)
}
