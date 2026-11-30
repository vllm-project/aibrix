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

package gateway

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"sigs.k8s.io/yaml"
)

// The Videos create/status rewriting is only safe if ext_proc holds the whole
// response before any of it reaches the client, and that mode is decided by
// configuration, not by the plugin: Envoy Gateway v1.2.8 never sets ext_proc's
// allow_mode_override, so a per-request ModeOverride is ignored. These tests read
// the deployed manifest, so the code and the configuration it depends on cannot
// drift apart silently.
const (
	gatewayPluginManifestPath = "../../../config/gateway/gateway-plugin/gateway-plugin.yaml"
	gatewayManifestPath       = "../../../config/gateway/gateway.yaml"
)

// kustomizeNamePrefix is applied by config/default to resource names and references.
const kustomizeNamePrefix = "aibrix-"

type manifestPathMatch struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

type manifestRouteMatch struct {
	Path *manifestPathMatch `json:"path"`
}

type manifestHTTPRoute struct {
	Metadata struct {
		Name        string            `json:"name"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Rules []struct {
			Matches     []manifestRouteMatch `json:"matches"`
			BackendRefs []map[string]any     `json:"backendRefs"`
		} `json:"rules"`
	} `json:"spec"`
}

type manifestExtensionPolicy struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		TargetRef struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"targetRef"`
		ExtProc []struct {
			ProcessingMode struct {
				Request *struct {
					Body string `json:"body"`
				} `json:"request"`
				Response *struct {
					Body string `json:"body"`
				} `json:"response"`
			} `json:"processingMode"`
		} `json:"extProc"`
	} `json:"spec"`
}

type gatewayPluginManifest struct {
	routes   map[string]manifestHTTPRoute
	policies map[string]manifestExtensionPolicy // keyed by the route their targetRef names
	// docs holds every document as free-form YAML, so a test can look for fields
	// the typed structs above deliberately do not know about.
	docs []map[string]interface{}
}

func gatewayManifestDocuments(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)

	var docs []string
	for _, doc := range regexp.MustCompile(`(?m)^---\s*$`).Split(string(raw), -1) {
		if strings.TrimSpace(doc) != "" {
			docs = append(docs, doc)
		}
	}
	return docs
}

func loadGatewayPluginManifest(t *testing.T) gatewayPluginManifest {
	t.Helper()
	parsed := gatewayPluginManifest{
		routes:   map[string]manifestHTTPRoute{},
		policies: map[string]manifestExtensionPolicy{},
	}
	for _, doc := range gatewayManifestDocuments(t, gatewayPluginManifestPath) {
		var kind struct {
			Kind string `json:"kind"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(doc), &kind))

		var free map[string]interface{}
		require.NoError(t, yaml.Unmarshal([]byte(doc), &free))
		parsed.docs = append(parsed.docs, free)

		switch kind.Kind {
		case "HTTPRoute":
			var route manifestHTTPRoute
			require.NoError(t, yaml.Unmarshal([]byte(doc), &route))
			parsed.routes[route.Metadata.Name] = route
		case "EnvoyExtensionPolicy":
			var policy manifestExtensionPolicy
			require.NoError(t, yaml.Unmarshal([]byte(doc), &policy))
			parsed.policies[policy.Spec.TargetRef.Name] = policy
		}
	}
	require.NotEmpty(t, parsed.routes)
	return parsed
}

func (m gatewayPluginManifest) policyFor(t *testing.T, routeName string) manifestExtensionPolicy {
	t.Helper()
	policy, ok := m.policies[routeName]
	require.True(t, ok, "no EnvoyExtensionPolicy targets route %q, so its requests would never reach ext_proc", routeName)
	require.Len(t, policy.Spec.ExtProc, 1)
	return policy
}

func (m gatewayPluginManifest) pathMatches(t *testing.T, routeName string) []manifestPathMatch {
	t.Helper()
	route, ok := m.routes[routeName]
	require.True(t, ok, "route %q is missing from the deployed manifest", routeName)

	matches := make([]manifestPathMatch, 0, len(route.Spec.Rules))
	for _, rule := range route.Spec.Rules {
		for _, match := range rule.Matches {
			require.NotNil(t, match.Path)
			matches = append(matches, *match.Path)
		}
	}
	return matches
}

// TestGatewayPluginManifest_VideoJSONResponsesAreBuffered is the configuration
// half of the create/status rewrite: with Buffered response bodies Envoy holds the
// response at its headers until ext_proc has processed the complete body, so an
// upstream create success cannot reach the client before the record is durably
// registered and the backend id replaced. Streamed would put those headers on the
// wire first, leaving no way to answer 503 for a failed registration.
func TestGatewayPluginManifest_VideoJSONResponsesAreBuffered(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)

	assert.Equal(t, []manifestPathMatch{{Type: "PathPrefix", Value: PathVideos}},
		manifest.pathMatches(t, "reserved-router-videos"))

	mode := manifest.policyFor(t, "reserved-router-videos").Spec.ExtProc[0].ProcessingMode
	require.NotNil(t, mode.Request)
	require.NotNil(t, mode.Response)
	assert.Equal(t, "Buffered", mode.Request.Body)
	assert.Equal(t, "Buffered", mode.Response.Body, "the Videos JSON responses must arrive whole and be held until the plugin answers")
}

// TestGatewayPluginManifest_VideoStreamingRoutesStayStreamed keeps the exception
// honest: the rendered video and the synchronous flow must never be buffered into
// the proxy's memory, and neither carries a job id to rewrite.
func TestGatewayPluginManifest_VideoStreamingRoutesStayStreamed(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)

	matches := manifest.pathMatches(t, "reserved-router-videos-streaming")
	require.Len(t, matches, 2)

	var regexMatch string
	for _, match := range matches {
		switch match.Type {
		case "Exact":
			assert.Equal(t, PathVideosSync, match.Value)
		case "RegularExpression":
			regexMatch = match.Value
		default:
			t.Fatalf("a PathPrefix match here would rank below the /v1/videos route and lose its streaming mode: %+v", match)
		}
	}

	// Envoy matches a safe_regex route on the whole path, so the same anchoring is
	// used here to check what this match does and does not cover.
	require.NotEmpty(t, regexMatch)
	contentRe, err := regexp.Compile("^(?:" + regexMatch + ")$")
	require.NoError(t, err)
	assert.True(t, contentRe.MatchString(PathVideos+"/aibrixjob-abc/content"))
	assert.False(t, contentRe.MatchString(PathVideos+"/aibrixjob-abc"), "a status poll must stay on the buffered route")
	assert.False(t, contentRe.MatchString(PathVideos), "create and list must stay on the buffered route")

	mode := manifest.policyFor(t, "reserved-router-videos-streaming").Spec.ExtProc[0].ProcessingMode
	require.NotNil(t, mode.Response)
	assert.Equal(t, "Streamed", mode.Response.Body)
}

// TestGatewayPluginManifest_SharedRouteKeepsStreamingAndDropsVideos checks the
// split actually happened. If /v1/videos were still matched by the shared route,
// the more specific videos route would still win, but a PathPrefix duplicate is
// exactly the kind of leftover that makes route precedence decide which response
// mode the Videos API gets.
func TestGatewayPluginManifest_SharedRouteKeepsStreamingAndDropsVideos(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)

	for _, match := range manifest.pathMatches(t, "reserved-router") {
		assert.NotEqual(t, PathVideos, match.Value, "the Videos API must be routed by its own policy")
	}

	mode := manifest.policyFor(t, "reserved-router").Spec.ExtProc[0].ProcessingMode
	require.NotNil(t, mode.Response)
	assert.Equal(t, "Streamed", mode.Response.Body, "SSE completions must keep being forwarded chunk by chunk")
}

// TestGatewayPluginManifest_SharedRouteServesMessagesAndAudio: the plugin can only
// read the model out of a body it receives, and it only receives requests that
// matched a reserved route first. The model routes alone cannot be reached, since
// they match on the model header ext_proc writes.
func TestGatewayPluginManifest_SharedRouteServesMessagesAndAudio(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)
	matches := manifest.pathMatches(t, "reserved-router")

	for _, path := range []string{
		PathChatCompletions,
		PathResponses,
		PathMessages,
		PathAudioTranscriptions,
		PathAudioTranslations,
	} {
		assert.Contains(t, matches, manifestPathMatch{Type: "PathPrefix", Value: path},
			"%s requests would never reach ext_proc", path)
	}

	// The JSON and multipart parsers both need the whole request body.
	mode := manifest.policyFor(t, "reserved-router").Spec.ExtProc[0].ProcessingMode
	require.NotNil(t, mode.Request)
	assert.Equal(t, "Buffered", mode.Request.Body)
}

// TestGatewayPluginManifest_SharedRouteServesScore: /v1/score has to match a reserved
// route before ext_proc can read its model, and it belongs on the shared one, whose
// streamed response mode passes the single JSON score body through unchanged.
func TestGatewayPluginManifest_SharedRouteServesScore(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)

	assert.Contains(t, manifest.pathMatches(t, "reserved-router"), manifestPathMatch{Type: "PathPrefix", Value: PathScore})
}

// TestGatewayPluginManifest_SharedRouteServesImageEdits: /v1/images/edits has to match a
// reserved route before ext_proc can read its model out of the multipart body, which needs
// the whole body buffered like the other multipart endpoints.
func TestGatewayPluginManifest_SharedRouteServesImageEdits(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)

	assert.Contains(t, manifest.pathMatches(t, "reserved-router"), manifestPathMatch{Type: "PathPrefix", Value: PathImagesEdits})

	mode := manifest.policyFor(t, "reserved-router").Spec.ExtProc[0].ProcessingMode
	require.NotNil(t, mode.Request)
	assert.Equal(t, "Buffered", mode.Request.Body)
}

func TestGatewayPluginManifest_SharedRouteServesNativeClassify(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)

	assert.Contains(t, manifest.pathMatches(t, "reserved-router"), manifestPathMatch{Type: "PathPrefix", Value: PathNativeClassify})
}

// TestGatewayPluginManifest_SharedRouteServesAudioSpeech: /v1/audio/speech has to match a
// reserved route before ext_proc can read its model, and it belongs on the shared one, whose
// streamed response mode passes the binary audio chunks through unchanged.
func TestGatewayPluginManifest_SharedRouteServesAudioSpeech(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)

	assert.Contains(t, manifest.pathMatches(t, "reserved-router"), manifestPathMatch{Type: "PathPrefix", Value: PathAudioSpeech})
}

// TestGatewayPluginManifest_SharedRouteServesAudioGenerate: /v1/audio/generate is a sibling of
// /v1/audio/speech, not a child, so the speech PathPrefix does not cover it and it needs a match
// of its own on the shared route, whose streamed response mode passes the audio through unchanged.
func TestGatewayPluginManifest_SharedRouteServesAudioGenerate(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)

	assert.Contains(t, manifest.pathMatches(t, "reserved-router"), manifestPathMatch{Type: "PathPrefix", Value: PathAudioGenerate})
}

// TestGatewayPluginManifest_SharedRouteServesAudioSpeechBatch: the batch endpoint has no match of
// its own. It relies on the /v1/audio/speech PathPrefix, which Envoy Gateway applies on path
// segment boundaries, so the manifest must keep a prefix match that is a parent segment of it.
func TestGatewayPluginManifest_SharedRouteServesAudioSpeechBatch(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)

	covered := false
	for _, match := range manifest.pathMatches(t, "reserved-router") {
		if match.Type == "PathPrefix" && strings.HasPrefix(PathAudioSpeechBatch, match.Value+"/") {
			covered = true
		}
	}
	assert.True(t, covered, "no PathPrefix match on the reserved router covers %s", PathAudioSpeechBatch)
}

// TestGatewayPluginManifest_SharedRouteServesChatCompletionsBatch: the batch endpoint has no
// match of its own. It relies on the /v1/chat/completions PathPrefix, which Envoy Gateway applies
// on path segment boundaries, so the manifest must keep a prefix match that is a parent segment
// of it.
func TestGatewayPluginManifest_SharedRouteServesChatCompletionsBatch(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)

	covered := false
	for _, match := range manifest.pathMatches(t, "reserved-router") {
		if match.Type == "PathPrefix" && strings.HasPrefix(PathChatCompletionsBatch, match.Value+"/") {
			covered = true
		}
	}
	assert.True(t, covered, "no PathPrefix match on the reserved router covers %s", PathChatCompletionsBatch)
}

// Check the source manifests as well as the generated xDS golden. A change to
// these manifests must preserve the readiness response even if the golden was
// left untouched.
func TestGatewayPluginManifest_ModelRouteReadinessFallback(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)
	fallback, ok := manifest.routes["reserved-router"]
	require.True(t, ok)
	require.Len(t, fallback.Spec.Rules, 1)
	assert.Empty(t, fallback.Spec.Rules[0].BackendRefs, "fallback should produce a local reply")
	assert.Equal(t, "true", fallback.Metadata.Annotations["gateway.envoyproxy.io/aibrix-model-route"])

	const listenerName = "$(AIBRIX_GATEWAY_NAMESPACE)/$(AIBRIX_GATEWAY_NAME)/http"
	const mapperPath = "/default_filter_chain/filters/0/typed_config/local_reply_config/mappers/-"
	var mappers []gjson.Result
	for _, doc := range gatewayManifestDocuments(t, gatewayManifestPath) {
		data, err := yaml.YAMLToJSON([]byte(doc))
		require.NoError(t, err)
		resource := gjson.ParseBytes(data)
		if resource.Get("kind").String() != "EnvoyPatchPolicy" {
			continue
		}
		for _, patch := range resource.Get("spec.jsonPatches").Array() {
			if patch.Get("name").String() != listenerName || patch.Get("operation.path").String() != mapperPath {
				continue
			}
			assert.Equal(t, "type.googleapis.com/envoy.config.listener.v3.Listener", patch.Get("type").String())
			assert.Equal(t, "add", patch.Get("operation.op").String())
			mappers = append(mappers, patch.Get("operation.value"))
		}
	}
	require.Len(t, mappers, 1, "the gateway HTTP listener must have one readiness mapper")
	mapper := mappers[0]
	assert.Equal(t, "503", mapper.Get("status_code").Raw)
	assert.Equal(t, "true", mapper.Get(`headers_to_add.#(header.key=="x-error-routing").header.value`).String())
	assert.Equal(t, "service_unavailable", mapper.Get("body_format_override.json_format.error.code").String())

	// Constraining the full predicate also guards the scope of the rewrite.
	const expression = "response.code_details == 'direct_response' && response.code in [500, 503] && " +
		"xds.route_metadata.filter_metadata['envoy-gateway']['resources'][0]['annotations']['aibrix-model-route'] == 'true'"
	filter := mapper.Get("filter.extension_filter")
	assert.Equal(t, "envoy.access_loggers.extension_filters.cel", filter.Get("name").String())
	assert.Equal(t, expression, strings.Join(strings.Fields(filter.Get("typed_config.expression").String()), " "))
}

// TestGatewayPluginManifest_NoUnsupportedModeOverrideField guards against the
// tempting one-line fix: EnvoyExtensionPolicy in Envoy Gateway v1.2.8 has no
// allowModeOverride field, so setting it would be dropped by the API server and
// the buffering would silently depend on a per-request override Envoy ignores.
// The walk is over parsed documents rather than the file's text, because the
// manifest's comments name the field precisely to say it is unsupported.
func TestGatewayPluginManifest_NoUnsupportedModeOverrideField(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)
	require.NotEmpty(t, manifest.docs)

	for _, doc := range manifest.docs {
		assert.Empty(t, findModeOverrideFields(doc, ""),
			"the manifest must not configure a mode-override field: Envoy Gateway v1.2.8 has none")
	}
}

// findModeOverrideFields returns the paths of every field in a parsed manifest
// document whose name is a spelling of allowModeOverride, ignoring case and
// separators so allow_mode_override is caught too.
func findModeOverrideFields(node interface{}, path string) []string {
	var found []string
	switch typed := node.(type) {
	case map[string]interface{}:
		for key, value := range typed {
			child := path + "." + key
			normalized := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(key))
			if normalized == "allowmodeoverride" {
				found = append(found, child)
			}
			found = append(found, findModeOverrideFields(value, child)...)
		}
	case []interface{}:
		for i, value := range typed {
			found = append(found, findModeOverrideFields(value, fmt.Sprintf("%s[%d]", path, i))...)
		}
	}
	return found
}

// TestGatewayPluginManifest_EveryPolicyTargetsAnExistingRoute catches a typo in a
// targetRef, which would leave a route with no ext_proc at all - for the Videos
// route that means public ids resolving to nothing.
func TestGatewayPluginManifest_EveryPolicyTargetsAnExistingRoute(t *testing.T) {
	manifest := loadGatewayPluginManifest(t)

	for target, policy := range manifest.policies {
		assert.Equal(t, "HTTPRoute", policy.Spec.TargetRef.Kind)
		assert.Contains(t, manifest.routes, target,
			"policy %q targets a route that is not in this manifest", policy.Metadata.Name)
	}
}
