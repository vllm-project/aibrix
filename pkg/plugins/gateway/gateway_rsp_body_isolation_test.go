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
	"context"
	"fmt"
	"testing"
	"time"

	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/assert"

	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

// Requests that arrive with the same traceparent share a request ID: an agent
// fanning out LLM calls inside one trace, or a client retrying. Their response
// chunks interleave, so the state kept between chunks must not be keyed by it.
func TestHandleResponseBodyIsolatesRequestsThatShareAnID(t *testing.T) {
	const requestID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const usageJSON = `ens": %d, "completion_tokens": 1, "total_tokens": %d}`

	for _, tt := range []struct {
		name   string
		stream bool
		// chunks returns the two response body chunks of a request that
		// reports the given number of prompt tokens.
		chunks func(promptTokens int64) (string, string)
	}{
		{
			name: "non-streamed body split across chunks",
			chunks: func(n int64) (string, string) {
				return `{"model": "test-model", "usage": {"prompt_tok`,
					fmt.Sprintf(usageJSON+`}`, n, n+1)
			},
		},
		{
			name:   "SSE line split across chunks",
			stream: true,
			chunks: func(n int64) (string, string) {
				return `data: {"choices": [], "usage": {"prompt_tok`,
					fmt.Sprintf(usageJSON+"}\n\n", n, n+1)
			},
		},
		{
			name:   "running usage held until the stream ends",
			stream: true,
			chunks: func(n int64) (string, string) {
				return fmt.Sprintf(`data: {"choices": [{"index": 0}], "usage": {"prompt_tok`+usageJSON+"}\n\n", n, n+1),
					"data: [DONE]\n\n"
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := &Server{}
			newRequest := func() *types.RoutingContext {
				routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", requestID, "")
				routerCtx.ReqPath = PathChatCompletions
				routerCtx.RequestTime = time.Now()
				return routerCtx
			}
			send := func(routerCtx *types.RoutingContext, chunk string, endOfStream bool) (*extProcPb.ProcessingResponse, bool, TokenUsage) {
				return server.HandleResponseBody(context.Background(), routerCtx, requestID,
					&extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_ResponseBody{
						ResponseBody: &extProcPb.HttpBody{Body: []byte(chunk), EndOfStream: endOfStream},
					}},
					utils.User{}, 0, "test-model", tt.stream, false)
			}

			first, second := newRequest(), newRequest()
			firstHead, firstTail := tt.chunks(10)
			secondHead, secondTail := tt.chunks(20)

			// Both requests are mid-response at the same time.
			send(first, firstHead, false)
			send(second, secondHead, false)

			for _, done := range []struct {
				routerCtx    *types.RoutingContext
				tail         string
				promptTokens int64
			}{{first, firstTail, 10}, {second, secondTail, 20}} {
				resp, complete, usage := send(done.routerCtx, done.tail, true)
				assert.Nil(t, resp.GetImmediateResponse(), "response was failed")
				assert.True(t, complete)
				assert.Equal(t, TokenUsage{
					PromptTokens:     done.promptTokens,
					CompletionTokens: 1,
					TotalTokens:      done.promptTokens + 1,
				}, usage)
			}
			assert.False(t, HasRequestBuffers(requestID))
		})
	}
}
