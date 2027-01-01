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

package util

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vllm-project/aibrix/pkg/types"
)

// TestPriorityForTier covers the tier table lookup: only the tiers the gateway
// maps resolve, and the match ignores case. The RequestHeaders phase trims the
// header value, so the lookup itself only normalizes case.
func TestPriorityForTier(t *testing.T) {
	tests := []struct {
		name     string
		tier     string
		want     int
		wantMaps bool
	}{
		{name: "batch", tier: "batch", want: 100, wantMaps: true},
		{name: "background", tier: "background", want: 1000, wantMaps: true},
		{name: "upper case", tier: "BATCH", want: 100, wantMaps: true},
		{name: "mixed case", tier: "Background", want: 1000, wantMaps: true},
		{name: "unknown tier", tier: "realtime", wantMaps: false},
		{name: "empty tier", tier: "", wantMaps: false},
		{name: "whitespace only", tier: "   ", wantMaps: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			priority, ok := PriorityForTier(tt.tier)
			assert.Equal(t, tt.wantMaps, ok)
			if tt.wantMaps {
				assert.Equal(t, tt.want, priority)
			}
		})
	}
}

func intPtr(value int) *int {
	return &value
}

// TestApplyPriorityTier_RewritesBody covers the body rewrite for a declared tier. Whether the
// deployment opted in, which header carries the tier and which request paths may carry a priority
// are the gateway's policy, tested there.
func TestApplyPriorityTier_RewritesBody(t *testing.T) {
	const body = `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`

	tests := []struct {
		name         string
		tier         string
		body         string
		wantPriority *int
	}{
		{
			name:         "batch sets priority 100",
			tier:         "batch",
			body:         body,
			wantPriority: intPtr(100),
		},
		{
			name: "no tier forwards the body byte for byte",
			tier: "",
			body: body,
		},
		{
			name: "an unmapped tier forwards the body byte for byte",
			tier: "realtime",
			body: body,
		},
		{
			name:         "background sets priority 1000",
			tier:         "background",
			body:         body,
			wantPriority: intPtr(1000),
		},
		{
			name:         "a priority the caller set is not overwritten",
			tier:         "batch",
			body:         `{"model":"test-model","priority":7,"messages":[]}`,
			wantPriority: intPtr(7),
		},
		{
			name:         "a caller priority of zero is not overwritten either",
			tier:         "background",
			body:         `{"model":"test-model","priority":0,"messages":[]}`,
			wantPriority: intPtr(0),
		},
		{
			// sjson turns a JSON array into an object instead of failing, so
			// the guard has to reject it before the rewrite is attempted.
			name: "a JSON array body is forwarded untouched",
			tier: "batch",
			body: `[1,2,3]`,
		},
		{
			name: "a JSON null body is forwarded untouched",
			tier: "batch",
			body: `null`,
		},
		{
			name: "a JSON string body is forwarded untouched",
			tier: "batch",
			body: `"hi"`,
		},
		{
			name: "a truncated body is forwarded untouched",
			tier: "batch",
			body: `{"model":"test-model"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			routingCtx := types.NewRoutingContext(context.Background(), "", "test-model", "", "req-priority", "u")
			routingCtx.ReqBody = []byte(tt.body)

			ApplyPriorityTier(routingCtx, tt.tier)

			if tt.wantPriority == nil {
				// The untouched cases must forward the very same slice contents,
				// not merely an equivalent JSON document.
				assert.Equal(t, tt.body, string(routingCtx.ReqBody))
				return
			}

			var decoded map[string]any
			require.NoError(t, json.Unmarshal(routingCtx.ReqBody, &decoded))
			assert.EqualValues(t, *tt.wantPriority, decoded["priority"])

			// Everything the caller sent has to survive the rewrite.
			var original map[string]any
			require.NoError(t, json.Unmarshal([]byte(tt.body), &original))
			for key, want := range original {
				assert.Equal(t, want, decoded[key], "field %q must survive the rewrite", key)
			}
		})
	}
}
