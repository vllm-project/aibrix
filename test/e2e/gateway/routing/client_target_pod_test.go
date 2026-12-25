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
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClientTargetPodHeaderIsIgnored checks that a client cannot choose where the
// gateway connects. original_destination_cluster connects to the address in the
// target-pod header, and a bodyless request never reaches the plugin's pod
// selection, so the header has to be removed before routing.
//
// The address used here is Envoy's admin interface, which listens only on the
// proxy pod's loopback: an answer from it means the header was honored.
func TestClientTargetPodHeaderIsIgnored(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method+" without a body", func(t *testing.T) {
			req, err := http.NewRequest(method, gatewayURL+"/server_info", nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("routing-strategy", "random")
			req.Header.Set("target-pod", "127.0.0.1:19000")

			resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
			require.NoError(t, err)
			defer func() {
				_ = resp.Body.Close()
			}()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "body: %s", body)
			assert.NotContains(t, string(body), "hot_restart_version", "reached the Envoy admin interface")
		})
	}
}
