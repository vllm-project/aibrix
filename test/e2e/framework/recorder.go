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
	"net/http"
	"regexp"
	"sort"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
)

// MockRequestRecord is a JSON-compatible request record returned by the mock app.
type MockRequestRecord struct {
	Sequence      int               `json:"sequence"`
	RequestID     string            `json:"request_id"`
	Path          string            `json:"path"`
	Headers       map[string]string `json:"headers"`
	RawBodyBase64 string            `json:"raw_body_base64"`
	ParsedJSON    json.RawMessage   `json:"parsed_json"`
	Pod           string            `json:"pod"`
	Engine        string            `json:"engine"`
	Role          string            `json:"role"`
	Outcome       string            `json:"outcome"`
	StatusCode    int               `json:"status_code"`
	Error         string            `json:"error"`
	Response      json.RawMessage   `json:"response"`
	DelayMS       int               `json:"delay_ms"`
}

// DecodeMockRequestRecords decodes and orders records returned by the mock app.
func DecodeMockRequestRecords(body []byte) ([]MockRequestRecord, error) {
	var records []MockRequestRecord
	if err := json.Unmarshal(body, &records); err != nil {
		return nil, fmt.Errorf("decode mock request records: %w", err)
	}

	sort.SliceStable(records, func(i, j int) bool {
		return records[i].Sequence < records[j].Sequence
	})
	return records, nil
}

// SelectSuccessfulPDLegs returns the unique successful prefill and decode legs.
func SelectSuccessfulPDLegs(
	records []MockRequestRecord,
	requestID, engine string,
) (prefill, decode MockRequestRecord, err error) {
	var prefills, decodes []MockRequestRecord
	for _, record := range records {
		if record.RequestID != requestID ||
			record.Engine != engine ||
			record.Outcome != "success" ||
			record.StatusCode != http.StatusOK {
			continue
		}

		switch record.Role {
		case "prefill":
			prefills = append(prefills, record)
		case "decode":
			decodes = append(decodes, record)
		}
	}

	if len(prefills) != 1 || len(decodes) != 1 {
		return MockRequestRecord{}, MockRequestRecord{}, fmt.Errorf(
			"expected exactly one successful prefill and decode leg, got %d prefill and %d decode",
			len(prefills), len(decodes),
		)
	}
	return prefills[0], decodes[0], nil
}

// QueryMockRequests reads request records through the Kubernetes pod proxy.
func QueryMockRequests(
	ctx context.Context,
	client kubernetes.Interface,
	namespace, podName, requestID string,
) ([]MockRequestRecord, error) {
	return queryMockRequests(ctx, client, namespace, podName, requestID, true)
}

// QueryAllMockRequests reads every request record the mock pod still holds.
// Records the gateway did not tag with a request ID - the PD decode abort,
// which the engine matches on its own rid - are only reachable this way.
func QueryAllMockRequests(
	ctx context.Context,
	client kubernetes.Interface,
	namespace, podName string,
) ([]MockRequestRecord, error) {
	return queryMockRequests(ctx, client, namespace, podName, "", false)
}

// QueryPDDispatchRequests returns the records of the requests the gateway sent to
// a vLLM SHFS pod for one gateway request. Both legs of a dispatch carry the
// gateway request ID plus a per-dispatch nonce, so the ID alone finds no record.
func QueryPDDispatchRequests(
	ctx context.Context,
	client kubernetes.Interface,
	namespace, podName, gatewayRequestID string,
) ([]MockRequestRecord, error) {
	records, err := QueryAllMockRequests(ctx, client, namespace, podName)
	if err != nil {
		return nil, err
	}
	return selectPDDispatchRecords(records, gatewayRequestID), nil
}

func selectPDDispatchRecords(records []MockRequestRecord, gatewayRequestID string) []MockRequestRecord {
	pattern := regexp.MustCompile("^" + regexp.QuoteMeta(gatewayRequestID) + "-[0-9a-f]{16}$")
	var matches []MockRequestRecord
	for _, record := range records {
		if pattern.MatchString(record.RequestID) {
			matches = append(matches, record)
		}
	}
	return matches
}

// WaitForPDDispatchRequestID waits until one of the prefill pods has recorded the
// vLLM SHFS prefill request of a gateway request, and returns the ID it carries.
// The decode request of the same dispatch must carry the same ID.
func WaitForPDDispatchRequestID(
	t *testing.T,
	client kubernetes.Interface,
	namespace string,
	prefillPods []string,
	gatewayRequestID string,
) string {
	t.Helper()
	var requestID string
	err := wait.PollUntilContextTimeout(context.Background(), time.Second, 2*time.Minute, true,
		func(ctx context.Context) (bool, error) {
			for _, podName := range prefillPods {
				records, err := QueryPDDispatchRequests(ctx, client, namespace, podName, gatewayRequestID)
				if err != nil {
					t.Logf("recorder query for prefill pod %q failed; retrying: %v", podName, err)
					continue
				}
				if len(records) > 0 {
					requestID = records[0].RequestID
					return true, nil
				}
			}
			return false, nil
		})
	if err != nil {
		t.Fatalf("wait for the prefill request of gateway request %q on pods %v: %v",
			gatewayRequestID, prefillPods, err)
	}
	return requestID
}

// WaitForMockRequestCount waits for exactly expected completed recorder entries
// for one request ID. A backend can finish after the gateway has returned, so
// callers should wait for the recorder rather than race the backend response.
func WaitForMockRequestCount(
	ctx context.Context,
	client kubernetes.Interface,
	namespace, podName, requestID string,
	expected int,
	timeout time.Duration,
) ([]MockRequestRecord, error) {
	var records []MockRequestRecord
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, timeout, true,
		func(ctx context.Context) (bool, error) {
			records, lastErr = QueryMockRequests(ctx, client, namespace, podName, requestID)
			if lastErr != nil || len(records) != expected {
				return false, nil
			}
			for _, record := range records {
				if record.Outcome == "" {
					return false, nil
				}
			}
			return true, nil
		})
	if err != nil {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf(
			"wait for %d mock request records for request ID %q on pod %q: %w",
			expected,
			requestID,
			podName,
			err,
		)
	}
	return records, nil
}

func queryMockRequests(
	ctx context.Context,
	client kubernetes.Interface,
	namespace, podName, requestID string,
	filterByRequestID bool,
) ([]MockRequestRecord, error) {
	if client == nil {
		return nil, fmt.Errorf("kubernetes client is nil")
	}
	request := client.CoreV1().RESTClient().Get().
		Namespace(namespace).
		Resource("pods").
		Name(podName).
		SubResource("proxy").
		Suffix("debug/requests")
	if filterByRequestID {
		request = request.Param("request_id", requestID)
	}
	body, err := request.Do(ctx).Raw()
	if err != nil {
		return nil, fmt.Errorf(
			"query mock requests for pod %q request ID %q: %w",
			podName,
			requestID,
			err,
		)
	}
	records, err := DecodeMockRequestRecords(body)
	if err != nil {
		return nil, fmt.Errorf(
			"query mock requests for pod %q request ID %q: %w",
			podName,
			requestID,
			err,
		)
	}
	return records, nil
}

func classifyPDRecords(records []MockRequestRecord, requestID, engine, role string) (bool, error) {
	matching := false
	successful := 0
	for _, record := range records {
		if record.RequestID != requestID || record.Engine != engine || record.Role != role {
			continue
		}
		matching = true
		if record.Outcome == "" {
			continue
		}
		if record.Outcome != "success" || record.StatusCode != http.StatusOK {
			return false, fmt.Errorf(
				"mock recorder rejected/failed pod %q role %q status code %d: %s",
				record.Pod,
				record.Role,
				record.StatusCode,
				record.Error,
			)
		}
		successful++
	}

	if !matching || successful != 1 {
		return false, nil
	}
	return true, nil
}

func findPDLegOutcome(
	records []MockRequestRecord,
	requestID, engine, role, expectedOutcome string,
) (MockRequestRecord, bool, error) {
	var matches []MockRequestRecord
	for _, record := range records {
		if record.RequestID != requestID || record.Engine != engine || record.Role != role {
			continue
		}
		if record.Outcome == "" {
			continue
		}
		if record.Outcome != expectedOutcome {
			return MockRequestRecord{}, false, fmt.Errorf(
				"mock recorder observed unexpected outcome on pod %q role %q: got %q status code %d: %s",
				record.Pod,
				record.Role,
				record.Outcome,
				record.StatusCode,
				record.Error,
			)
		}
		matches = append(matches, record)
	}
	if len(matches) == 0 {
		return MockRequestRecord{}, false, nil
	}
	if len(matches) != 1 {
		return MockRequestRecord{}, false, fmt.Errorf(
			"expected exactly one %s recorder entry for pod role %q, got %d",
			expectedOutcome,
			role,
			len(matches),
		)
	}
	return matches[0], true, nil
}

// WaitForPDLegOutcome waits for one recorder entry with the requested outcome.
func WaitForPDLegOutcome(
	t *testing.T,
	client kubernetes.Interface,
	namespace, podName, requestID, engine, role, expectedOutcome string,
) MockRequestRecord {
	t.Helper()
	var lastRecords []byte
	var matched MockRequestRecord
	var ready bool
	err := wait.PollUntilContextTimeout(
		context.Background(),
		time.Second,
		2*time.Minute,
		true,
		func(ctx context.Context) (bool, error) {
			records, err := QueryMockRequests(ctx, client, namespace, podName, requestID)
			if err != nil {
				t.Logf("recorder query for pod %q failed; retrying: %v", podName, err)
				return false, nil
			}
			lastRecords, _ = json.Marshal(records)
			matched, ready, err = findPDLegOutcome(
				records, requestID, engine, role, expectedOutcome,
			)
			return ready, err
		},
	)
	if err != nil {
		t.Fatalf(
			"wait for %s PD leg on pod %q for request ID %q: %v; last recorder JSON: %s",
			expectedOutcome,
			podName,
			requestID,
			err,
			lastRecords,
		)
	}
	return matched
}

// WaitForPDLegOutcomeOnPods waits for an outcome across a set of candidate
// pods. This is used when a gateway returns an error before exposing routing
// headers for the selected pods.
func WaitForPDLegOutcomeOnPods(
	t *testing.T,
	client kubernetes.Interface,
	namespace string,
	podNames []string,
	requestID, engine, role, expectedOutcome string,
) MockRequestRecord {
	t.Helper()
	var lastRecords []byte
	var matched MockRequestRecord
	var ready bool
	err := wait.PollUntilContextTimeout(
		context.Background(),
		time.Second,
		2*time.Minute,
		true,
		func(ctx context.Context) (bool, error) {
			for _, podName := range podNames {
				records, err := QueryMockRequests(ctx, client, namespace, podName, requestID)
				if err != nil {
					continue
				}
				lastRecords, _ = json.Marshal(records)
				matched, ready, err = findPDLegOutcome(
					records, requestID, engine, role, expectedOutcome,
				)
				if err != nil || ready {
					return ready, err
				}
			}
			return false, nil
		},
	)
	if err != nil {
		t.Fatalf(
			"wait for %s PD leg role %q for request ID %q: %v; last recorder JSON: %s",
			expectedOutcome,
			role,
			requestID,
			err,
			lastRecords,
		)
	}
	return matched
}

// WaitForSuccessfulPDLegs waits for one successful HTTP-200 recorder entry per PD role.
func WaitForSuccessfulPDLegs(
	t *testing.T,
	client kubernetes.Interface,
	namespace, prefillPod, decodePod, requestID, engine string,
) (prefill, decode MockRequestRecord) {
	t.Helper()
	var lastPrefill, lastDecode []byte
	var successfulPrefill, successfulDecode []MockRequestRecord
	err := wait.PollUntilContextTimeout(
		context.Background(),
		time.Second,
		2*time.Minute,
		true,
		func(ctx context.Context) (bool, error) {
			prefillRecords, err := QueryMockRequests(ctx, client, namespace, prefillPod, requestID)
			if err != nil {
				if apierrors.IsNotFound(err) {
					prefillRecords = nil
				} else {
					t.Logf("recorder query for prefill pod %q failed; retrying: %v", prefillPod, err)
					prefillRecords = nil
				}
			}
			decodeRecords, err := QueryMockRequests(ctx, client, namespace, decodePod, requestID)
			if err != nil {
				if apierrors.IsNotFound(err) {
					decodeRecords = nil
				} else {
					t.Logf("recorder query for decode pod %q failed; retrying: %v", decodePod, err)
					decodeRecords = nil
				}
			}
			lastPrefill, _ = json.Marshal(prefillRecords)
			lastDecode, _ = json.Marshal(decodeRecords)

			if ready, err := classifyPDRecords(prefillRecords, requestID, engine, "prefill"); err != nil {
				return false, err
			} else if !ready {
				return false, nil
			}
			if ready, err := classifyPDRecords(decodeRecords, requestID, engine, "decode"); err != nil {
				return false, err
			} else if !ready {
				return false, nil
			}
			successfulPrefill = prefillRecords
			successfulDecode = decodeRecords
			return true, nil
		},
	)
	if err != nil {
		t.Fatalf(
			"wait for successful PD legs for request ID %q: %v; "+
				"last prefill recorder JSON: %s; last decode recorder JSON: %s",
			requestID,
			err,
			lastPrefill,
			lastDecode,
		)
	}
	prefill, decode, err = SelectSuccessfulPDLegs(
		append(successfulPrefill, successfulDecode...),
		requestID,
		engine,
	)
	if err != nil {
		t.Fatalf("select successful PD legs for request ID %q: %v", requestID, err)
	}
	return prefill, decode
}
