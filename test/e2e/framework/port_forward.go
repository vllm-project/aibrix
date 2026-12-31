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
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
)

// ForwardPodPort connects to one specific replica on an ephemeral loopback port.
func ForwardPodPort(t *testing.T, client kubernetes.Interface, namespace, pod string, port int) string {
	t.Helper()
	transport, upgrade, err := spdy.RoundTripperFor(buildKubernetesConfig(t))
	require.NoError(t, err)
	url := client.CoreV1().RESTClient().Post().Namespace(namespace).Resource("pods").
		Name(pod).SubResource("portforward").URL()
	dialer := spdy.NewDialer(upgrade, &http.Client{Transport: transport}, http.MethodPost, url)
	stop, ready := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(stop) })
	forward, err := portforward.NewOnAddresses(dialer, []string{"127.0.0.1"}, []string{":" + strconv.Itoa(port)},
		stop, ready, io.Discard, io.Discard)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- forward.ForwardPorts() }()
	select {
	case err := <-done:
		t.Fatalf("forwarding to %s/%s:%d stopped before ready: %v", namespace, pod, port, err)
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out forwarding to %s/%s:%d", namespace, pod, port)
	case <-ready:
	}
	ports, err := forward.GetPorts()
	require.NoError(t, err)
	return "127.0.0.1:" + strconv.Itoa(int(ports[0].Local))
}
