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

package lambdacloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/vllm-project/aibrix/apps/console/api/resource_manager/types"
	"github.com/vllm-project/aibrix/apps/console/api/store"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestProvisionRollsBackInstancesOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var launches int
	var terminated []string
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		if r.Body != nil {
			defer func() { _ = r.Body.Close() }()
		}
		var body string
		switch r.Method + " " + r.URL.Path {
		case "GET /instance-types":
			body = `{"data":{"gpu_1x_h100":{"instance_type":{"specs":{"gpus":1}},"regions_with_capacity_available":[{"name":"us-east-1"}]}}}`
		case "POST /instance-operations/launch":
			launches++
			if launches == 3 {
				cancel()
				return nil, r.Context().Err()
			}
			body = fmt.Sprintf(`{"data":{"instance_ids":["vm-%d"]}}`, launches)
		case "POST /instance-operations/terminate":
			if _, ok := r.Context().Deadline(); !ok {
				t.Error("rollback has no deadline")
			}
			var req struct {
				IDs []string `json:"instance_ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatal(err)
			}
			terminated = append(terminated, req.IDs...)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	st := store.NewMemoryStore(nil)
	t.Cleanup(func() { _ = st.Close() })
	p, err := newProvisioner(st, &Config{
		BaseURL:     "http://cloud.invalid",
		APIKey:      "test",
		SSHKeyNames: []string{"test"},
		HTTPClient:  &http.Client{Transport: transport},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	replicas := 3
	groups := []types.ResourceGroupSpec{{GpusPerReplica: 1, Replicas: &replicas}}
	_, err = p.Provision(ctx, &types.ResourceProvision{
		IdempotencyKey: "job",
		Spec:           types.ResourceProvisionSpec{Groups: &groups},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Provision error = %v, want context.Canceled", err)
	}
	if !slices.Equal(terminated, []string{"vm-1", "vm-2"}) {
		t.Errorf("terminated instances = %v, want both launched instances", terminated)
	}
}
