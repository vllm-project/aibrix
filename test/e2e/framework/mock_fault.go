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
	"context"
	"encoding/json"
	"fmt"

	"k8s.io/client-go/kubernetes"
)

// MockFault is the persistent fault a mock engine pod answers with until it is cleared
// (POST /debug/fault in development/app/app.py). A nil status leaves that part healthy: it is
// sent as null, which clears the field there. omitempty would drop it instead, and the endpoint
// merges what it is sent into the fault already set, so a status set earlier would stay, and a
// fault with no status at all would be rejected as an empty body.
type MockFault struct {
	// HealthStatus is what GET /health answers, as the gateway's pod blacklist probe sees it.
	HealthStatus *int `json:"health_status"`
	// RequestStatus is what every completion request answers, whoever sent it.
	RequestStatus *int `json:"request_status"`
}

// Status returns a pointer to code, for MockFault's fields.
func Status(code int) *int { return &code }

// SetMockFault makes the mock engine pod fail as fault says, through the API server proxy, and
// leaves it failing until ClearMockFault. Kubernetes keeps the pod Ready: its readiness route is
// not affected.
func SetMockFault(ctx context.Context, client kubernetes.Interface, namespace, podName string, fault MockFault) error {
	body, err := json.Marshal(fault)
	if err != nil {
		return err
	}
	_, err = client.CoreV1().RESTClient().Post().
		Namespace(namespace).
		Resource("pods").
		Name(podName).
		SubResource("proxy").
		Suffix("debug/fault").
		SetHeader("Content-Type", "application/json").
		Body(body).
		Do(ctx).Raw()
	if err != nil {
		return fmt.Errorf("set mock fault on pod %q: %w", podName, err)
	}
	return nil
}

// ClearMockFault makes the mock engine pod healthy again.
func ClearMockFault(ctx context.Context, client kubernetes.Interface, namespace, podName string) error {
	_, err := client.CoreV1().RESTClient().Delete().
		Namespace(namespace).
		Resource("pods").
		Name(podName).
		SubResource("proxy").
		Suffix("debug/fault").
		Do(ctx).Raw()
	if err != nil {
		return fmt.Errorf("clear mock fault on pod %q: %w", podName, err)
	}
	return nil
}
