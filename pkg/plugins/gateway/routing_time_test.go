/*
Copyright 2024 The Aibrix Team.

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
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/vllm-project/aibrix/pkg/types"
	"google.golang.org/grpc/metadata"
	v1 "k8s.io/api/core/v1"
)

func TestRoutingStart(t *testing.T) {
	entry := time.Now()
	ingress := entry.Add(-125 * time.Millisecond)
	stamp := func(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }
	const key = "x-aibrix-request-start-ns"
	for _, tc := range []struct {
		name   string
		values []string
		want   time.Time
	}{
		{"envoy", []string{stamp(ingress)}, ingress},
		{"missing", nil, entry},
		{"malformed", []string{"bad"}, entry},
		{"duplicate", []string{stamp(ingress), stamp(ingress)}, entry},
		{"future", []string{stamp(entry.Add(time.Second))}, entry},
		{"stale", []string{stamp(entry.Add(-11 * time.Minute))}, entry},
	} {
		ctx := metadata.NewIncomingContext(context.Background(), metadata.MD{key: tc.values})
		if got := routingStart(ctx, entry); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRoutingDelayIncludesEnvoyIngress(t *testing.T) {
	r := types.NewRoutingContext(context.Background(), "", "", "", "id", "")
	defer r.Delete()
	if r.RoutingStart() != r.RequestTime {
		t.Fatal("missing ingress time should use the request clock")
	}
	start := r.RequestTime
	r.RoutingStartTime = start.Add(-125 * time.Millisecond)
	r.SetTargetPod(&v1.Pod{})
	if r.GetRoutingDelay() < 125*time.Millisecond || r.RequestTime != start {
		t.Fatalf("routing delay %v, request time shifted by %v", r.GetRoutingDelay(), r.RequestTime.Sub(start))
	}
}
