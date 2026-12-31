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
	"bytes"
	"context"
	"strconv"
	"testing"

	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/mock"
	"google.golang.org/protobuf/proto"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/types"
)

func BenchmarkFragmentedSSELine(b *testing.B) {
	const chunkSize = 4096
	prefix, suffix := `data: {"choices":[{"delta":{"content":"`, "\"}}]}\n\n"
	for _, size := range []int{64, 256, 512} {
		b.Run(strconv.Itoa(size)+"KiB", func(b *testing.B) {
			body := append([]byte(prefix), bytes.Repeat([]byte("x"), size*1024-len(prefix)-len(suffix))...)
			body = append(body, suffix...)
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for end := chunkSize; end <= len(body); end += chunkSize {
					_, _, resp := processStreamingResponse("bench-fragment", body[end-chunkSize:end], end == len(body))
					if resp != nil {
						b.Fatal(resp)
					}
				}
			}
		})
	}
}

// BenchmarkHandleResponseBody_SSEStream measures per-stream SSE ResponseBody
// handling plus protobuf marshaling across 200 chunks (199 intermediate delta
// chunks plus 1 final usage+[DONE] chunk), capturing the allocation and
// wire-encoding overhead of empty pass-through responses.
func BenchmarkHandleResponseBody_SSEStream(b *testing.B) {
	silenceGatewayBenchKlog(b)
	mockCache := &MockCache{Cache: cache.NewForTest()}
	mockCache.On("DoneRequestTrace", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return().Maybe()
	server := &Server{cache: mockCache}

	const totalChunks = 200
	chunks := make([]*extProcPb.ProcessingRequest, totalChunks)
	deltaPayload := []byte(`data: {"id":"cmpl-bench","object":"chat.completion.chunk","model":"test-model","choices":[{"index":0,"delta":{"content":"tok"}}]}` + "\n\n")
	for i := 0; i < totalChunks-1; i++ {
		chunks[i] = &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: deltaPayload},
			},
		}
	}
	chunks[totalChunks-1] = &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`data: {"id":"cmpl-bench","object":"chat.completion.chunk","model":"test-model","choices":[],"usage":{"prompt_tokens":32,"completion_tokens":199,"total_tokens":231}}` + "\n\ndata: [DONE]\n\n"),
				EndOfStream: true,
			},
		},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reqID := "bench-sse-" + strconv.Itoa(i)
		rc := types.NewRoutingContext(context.Background(), "", "test-model", "", reqID, "")
		rc.ReqPath = PathChatCompletions
		rc.Stream = true
		st := &processState{
			ctx:       context.Background(),
			requestID: reqID,
			model:     "test-model",
			routerCtx: rc,
			stream:    true,
		}
		for _, req := range chunks {
			resp, err := server.handleProcessingRequest(st, req)
			if err != nil {
				b.Fatalf("handleProcessingRequest failed: %v", err)
			}
			out, err := proto.Marshal(resp)
			if err != nil || len(out) == 0 {
				b.Fatalf("proto.Marshal failed: err=%v len=%d", err, len(out))
			}
		}
		streamBuffers.Delete(rc.TrackerKey())
		streamUsage.Delete(rc.TrackerKey())
		rc.Delete()
	}
}
