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

package encode

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/types"
)

func TestEncoderRequestCarriesOneItemVerbatim(t *testing.T) {
	image := `{"type":"image_url","image_url":{"url":"https://x/cat.png"},  "uuid":"u1"}`
	audio := `{"type":"input_audio","input_audio":{"data":"AAA","format":"wav"}}`
	body := []byte(`{"model":"qwen-vl","stream":true,"max_tokens":64,
		"mm_processor_kwargs":{"max_pixels":1024},
		"messages":[
			{"role":"system","content":"be brief"},
			{"role":"user","content":[{"type":"text","text":"what is this?"},` + image + `]},
			{"role":"user","content":[` + audio + `]}]}`)

	items := MediaItems(body)
	require.Equal(t, []string{image, audio}, items)

	req, err := requestBody(body, items[0])
	require.NoError(t, err)
	assert.Equal(t, `"qwen-vl"`, gjson.GetBytes(req, "model").Raw)
	assert.Equal(t, "false", gjson.GetBytes(req, "stream").Raw)
	assert.Equal(t, `{"max_pixels":1024}`, gjson.GetBytes(req, "mm_processor_kwargs").Raw)
	assert.Equal(t, "user", gjson.GetBytes(req, "messages.0.role").String())
	// Byte for byte, so the encoder and the prefill instance hash the same item.
	assert.Equal(t, `[`+image+`]`, gjson.GetBytes(req, "messages.0.content").Raw)
	assert.Equal(t, "1", gjson.GetBytes(req, "max_tokens").Raw)

	assert.Empty(t, MediaItems([]byte(`{"messages":[{"role":"user","content":"hi"}]}`)))
}

func TestEncodeRejectsPodWithoutAddress(t *testing.T) {
	executor := NewExecutor(nil)
	ctx := types.NewRoutingContext(context.Background(), "test", "qwen-vl", "", "req-1", "user")
	defer ctx.Delete()
	ctx.ReqPath = "/v1/chat/completions"
	ctx.ReqBody = []byte(`{"model":"qwen-vl","messages":[{"role":"user","content":"hi"}]}`)
	item := `{"type":"image_url","image_url":{"url":"https://x/a.png"}}`

	_, err := executor.encode(ctx, nil, 0, item, time.Second)
	require.Error(t, err)

	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "encoder-0"}}
	_, err = executor.encode(ctx, pod, 0, item, time.Second)
	require.Error(t, err)
}

type recordingRoundTripper struct {
	host string
}

func (r *recordingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.host = req.URL.Host
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("{}")),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

func TestEncodeUsesBracketedIPv6Host(t *testing.T) {
	transport := &recordingRoundTripper{}
	executor := NewExecutor(&http.Client{Transport: transport})
	ctx := types.NewRoutingContext(context.Background(), "test", "qwen-vl", "", "req-ipv6", "user")
	defer ctx.Delete()
	ctx.ReqPath = "/v1/chat/completions"
	ctx.ReqBody = []byte(`{"model":"qwen-vl","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x/a.png"}}]}]}`)
	item := `{"type":"image_url","image_url":{"url":"https://x/a.png"}}`
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "encode-0",
			Namespace: "default",
			Labels:    map[string]string{constants.ModelLabelPort: "8000"},
		},
		Status: v1.PodStatus{PodIP: "2001:db8::1"},
	}

	_, err := executor.encode(ctx, pod, 0, item, time.Second)
	require.NoError(t, err)
	if transport.host != "[2001:db8::1]:8000" {
		t.Fatalf("encode request host = %q, want %q", transport.host, "[2001:db8::1]:8000")
	}
}

func TestEncodeForwardsMockFaultHeaders(t *testing.T) {
	headers := map[string]string{
		"x-aibrix-mock-fail":                 "encode",
		"x-aibrix-mock-delay-ms":             "25",
		"x-aibrix-mock-delay-role":           "encode",
		"x-aibrix-mock-stream-stall-ms":      "50",
		"x-aibrix-mock-first-token-stall-ms": "75",
	}
	var received http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = r.Header.Clone()
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	host, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	require.NoError(t, err)
	executor := NewExecutor(srv.Client())
	ctx := types.NewRoutingContext(context.Background(), "test", "qwen-vl", "", "mock-encode", "")
	defer ctx.Delete()
	ctx.ReqPath = "/v1/chat/completions"
	ctx.ReqBody = []byte(`{"model":"qwen-vl","messages":[{"role":"user","content":"describe the image"}]}`)
	ctx.ReqHeaders = headers
	item := `{"type":"image_url","image_url":{"url":"https://x/a.png"}}`
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "encode-0", Labels: map[string]string{constants.ModelLabelPort: port}}, Status: v1.PodStatus{PodIP: host}}
	_, err = executor.encode(ctx, pod, 0, item, time.Second)
	require.NoError(t, err)
	for key, value := range headers {
		assert.Equal(t, value, received.Get(key), "outbound header %s", key)
	}
}

type encodeReply struct {
	status int
	body   string
}

// encoderStub answers each encode request by the image URL it carries.
type encoderStub struct {
	replies map[string]encodeReply
	calls   *atomic.Int32
}

func (e encoderStub) RoundTrip(req *http.Request) (*http.Response, error) {
	e.calls.Add(1)
	body, _ := io.ReadAll(req.Body)
	reply := e.replies[gjson.GetBytes(body, "messages.0.content.0.image_url.url").String()]
	return &http.Response{
		StatusCode: reply.status,
		Body:       io.NopCloser(strings.NewReader(reply.body)),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

func TestEncodeMediaSetsEncoderTransferParams(t *testing.T) {
	pod := func(name, role string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels:    map[string]string{"roleset-name": "rs-0", "role-name": role, constants.ModelLabelPort: "8000"},
			},
			Status: v1.PodStatus{PodIP: "10.0.0.1"},
		}
	}
	target := pod("prefill-0", "prefill")
	pods := []*v1.Pod{target, pod("encode-0", "encode"), pod("encode-1", "encode")}
	// The client repeats the field; vLLM would read the last copy.
	body := `{"model":"qwen-vl","ec_transfer_params":{"x":1},"messages":[{"role":"user","content":[` +
		`{"type":"image_url","image_url":{"url":"a"}},{"type":"image_url","image_url":{"url":"b"}}]}],` +
		`"ec_transfer_params":{"other":{"peer_host":"203.0.113.7"}}}`
	params := func(hash, host string) encodeReply {
		return encodeReply{http.StatusOK, `{"choices":[],"ec_transfer_params":{"` + hash + `":{"peer_host":"` + host + `"}}}`}
	}
	none := encodeReply{http.StatusOK, `{"choices":[]}`}
	tooLarge := encodeReply{http.StatusOK, `{"pad":"` + strings.Repeat("x", 1<<20) +
		`","ec_transfer_params":{"b":{"peer_host":"10.0.0.2"}}}`}

	for _, tc := range []struct {
		name    string
		body    string
		replies map[string]encodeReply
		want    string
	}{
		{"encoders return params", body,
			map[string]encodeReply{"a": params("a", "10.0.0.1"), "b": params("b", "10.0.0.2")},
			`{"a":{"peer_host":"10.0.0.1"},"b":{"peer_host":"10.0.0.2"}}`},
		{"encoders return none", body,
			map[string]encodeReply{"a": none, "b": none}, ""},
		{"same hash keeps the first item's params", body,
			map[string]encodeReply{"a": params("h", "10.0.0.1"), "b": params("h", "10.0.0.2")},
			`{"h":{"peer_host":"10.0.0.1"}}`},
		{"failed encoder", body,
			map[string]encodeReply{"a": params("a", "10.0.0.1"), "b": {http.StatusInternalServerError, "boom"}},
			`{"a":{"peer_host":"10.0.0.1"}}`},
		{"invalid encoder response", body,
			map[string]encodeReply{"a": params("a", "10.0.0.1"), "b": {http.StatusOK, `{"ec_transfer_params":{"b":{"peer_host":"10.0.0.2"}}`}},
			`{"a":{"peer_host":"10.0.0.1"}}`},
		{"encoder response over the cap", body,
			map[string]encodeReply{"a": params("a", "10.0.0.1"), "b": tooLarge},
			`{"a":{"peer_host":"10.0.0.1"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := types.NewRoutingContext(context.Background(), "test", "qwen-vl", "", "req-ec", "user")
			defer ctx.Delete()
			ctx.ReqPath = "/v1/chat/completions"
			ctx.ReqBody = []byte(tc.body)

			stub := encoderStub{replies: tc.replies, calls: &atomic.Int32{}}
			NewExecutor(&http.Client{Transport: stub}).EncodeMedia(ctx, pods, target, time.Second)

			assert.EqualValues(t, 2, stub.calls.Load())
			copies := 0
			if tc.want != "" {
				copies = 1
			}
			assert.Equal(t, copies, strings.Count(string(ctx.ReqBody), `"ec_transfer_params"`))
			assert.Equal(t, tc.want, gjson.GetBytes(ctx.ReqBody, "ec_transfer_params").Raw)
			assert.Len(t, MediaItems(ctx.ReqBody), 2)
			assert.Equal(t, string(ctx.ReqBody) != tc.body, ctx.ReqBodyMutated())
		})
	}
}

func TestEncodeMediaKeepsBodyWhenParamsCannotBeSet(t *testing.T) {
	target := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "prefill-0",
			Labels: map[string]string{"roleset-name": "rs-0", "role-name": "prefill", constants.ModelLabelPort: "8000"},
		},
		Status: v1.PodStatus{PodIP: "10.0.0.1"},
	}
	encoder := target.DeepCopy()
	encoder.Name = "encode-0"
	encoder.Labels["role-name"] = "encode"
	// Trailing bytes: the media items are still found, but the body can't be rewritten.
	body := `{"model":"qwen-vl","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"a"}}]}]} x`

	ctx := types.NewRoutingContext(context.Background(), "test", "qwen-vl", "", "req-ec", "user")
	defer ctx.Delete()
	ctx.ReqPath = "/v1/chat/completions"
	ctx.ReqBody = []byte(body)

	stub := encoderStub{
		replies: map[string]encodeReply{"a": {http.StatusOK, `{"ec_transfer_params":{"a":{}}}`}},
		calls:   &atomic.Int32{},
	}
	NewExecutor(&http.Client{Transport: stub}).EncodeMedia(ctx, []*v1.Pod{target, encoder}, target, time.Second)

	assert.EqualValues(t, 1, stub.calls.Load())
	assert.Equal(t, body, string(ctx.ReqBody))
	assert.False(t, ctx.ReqBodyMutated())
}

func TestEncodeMediaDropsClientParamsWithoutEncoders(t *testing.T) {
	const image = `{"role":"user","content":[{"type":"image_url","image_url":{"url":"a"}}]}`
	for name, labels := range map[string]map[string]string{
		"no encoders in the roleset": {"roleset-name": "rs-0", "role-name": "prefill"},
		"no roleset":                 {"role-name": "prefill"},
	} {
		t.Run(name, func(t *testing.T) {
			target := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "prefill-0", Labels: labels}}
			ctx := types.NewRoutingContext(context.Background(), "test", "qwen-vl", "", "req-ec", "user")
			defer ctx.Delete()
			ctx.ReqPath = "/v1/chat/completions"
			ctx.ReqBody = []byte(`{"model":"qwen-vl","messages":[` + image + `],` +
				`"ec_transfer_params":{"a":{"peer_host":"10.9.9.9"}}}`)

			NewExecutor(&http.Client{}).EncodeMedia(ctx, []*v1.Pod{target}, target, time.Second)

			assert.False(t, gjson.GetBytes(ctx.ReqBody, "ec_transfer_params").Exists())
			assert.Len(t, MediaItems(ctx.ReqBody), 1)
			assert.True(t, ctx.ReqBodyMutated())
		})
	}
}

func TestSetTransferParamsDropsEveryClientCopy(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"model":"m"`)
	for i := 0; i < 50000; i++ {
		b.WriteString(`,"ec_transfer_params":{"x":1}`)
	}
	b.WriteString(`,"messages":[{"role":"user", "content":"hi"}]}`)

	start := time.Now()
	out, changed, err := setTransferParams([]byte(b.String()), []byte(`{"a":{}}`))
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Less(t, time.Since(start), time.Second)
	assert.Equal(t, `{"model":"m","messages":[{"role":"user", "content":"hi"}],"ec_transfer_params":{"a":{}}}`, string(out))

	out, changed, err = setTransferParams([]byte(`{"ec_transfer_params":{"x":1}}`), nil)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, `{}`, string(out))

	untouched := []byte(`{ "model": "m" }`)
	out, changed, err = setTransferParams(untouched, nil)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, untouched, out)
}
