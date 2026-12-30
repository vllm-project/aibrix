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

package prefixsync

import "context"

// Message carries one encoded batch. ID is optional and used only for diagnostics.
type Message struct {
	ID      string
	Source  string
	Payload []byte
}

// Transport exchanges prefix updates for one gateway. Publish and Read run concurrently.
// Each gateway needs its own reader so all replicas receive every publisher's updates.
//
// Messages may arrive in any order and more than once. Aim to retain them for
// prefixcacheindexer.EvictionDuration() so a new reader can replay recent updates.
// A shorter history can leave a new reader cold until a prefix is refreshed.
type Transport interface {
	// Publish stores the source and binary payloads unchanged. Each payload is at
	// most 32 KiB including metadata. After an error the caller retries as many
	// updates as still fit in its pending queue.
	Publish(ctx context.Context, source string, payloads [][]byte) error

	// Read returns retained messages first and then new ones. The transport owns the read
	// position. Messages returned with an error are still applied; the position must not move
	// past any others. When there are none, Read should wait for some time or until ctx is
	// canceled, and then return an empty batch.
	Read(ctx context.Context) ([]Message, error)
}
