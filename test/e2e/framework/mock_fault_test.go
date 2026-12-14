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

package e2eframework

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A nil status is sent as null, which POST /debug/fault clears; leaving the field out would
// keep what an earlier fault set, and an empty body is rejected.
func TestMockFault_NilStatusIsSentAsNull(t *testing.T) {
	cases := []struct {
		name  string
		fault MockFault
		want  string
	}{
		{"health only", MockFault{HealthStatus: Status(503)}, `{"health_status":503,"request_status":null}`},
		{"request only", MockFault{RequestStatus: Status(500)}, `{"health_status":null,"request_status":500}`},
		{
			"both",
			MockFault{HealthStatus: Status(503), RequestStatus: Status(500)},
			`{"health_status":503,"request_status":500}`,
		},
		{"neither", MockFault{}, `{"health_status":null,"request_status":null}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := json.Marshal(tc.fault)
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(got))
		})
	}
}
