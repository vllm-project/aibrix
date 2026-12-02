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

// DefaultGRPCMaxBodyBytes is the default largest request or response body the
// plugin accepts from Envoy over ext_proc. It matches the default Envoy
// bufferLimit (4 MiB), so a body Envoy admits is never rejected here.
const DefaultGRPCMaxBodyBytes = 4 * 1024 * 1024

// GRPCFramingMarginBytes is the headroom the plugin's gRPC receive limit keeps
// above the body limit. A buffered body reaches the plugin wrapped in an
// ext_proc ProcessingRequest: the HttpBody tag, a length varint and
// end_of_stream, then the ProcessingRequest tag and length. That is 14 bytes
// for a 4 MiB body, but it grows when Envoy also sends metadata_context,
// attributes or protocol_config, so a fixed margin covers it instead of an
// exact count. Without it, a body within 14 bytes of an equal bufferLimit
// passed Envoy and then failed here with a 500 (#3703).
const GRPCFramingMarginBytes = 64 * 1024

// GRPCMaxRecvMsgSize returns the gRPC MaxRecvMsgSize for a body limit (the
// AIBRIX_GRPC_MAX_MESSAGE_SIZE_BYTES value). The body limit is the largest
// body the plugin accepts; the framing margin is added on top. A non-positive
// limit falls back to DefaultGRPCMaxBodyBytes.
func GRPCMaxRecvMsgSize(bodyLimit int) int {
	if bodyLimit <= 0 {
		bodyLimit = DefaultGRPCMaxBodyBytes
	}
	return bodyLimit + GRPCFramingMarginBytes
}
