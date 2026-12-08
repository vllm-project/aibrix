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

package kvcache

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sglangSaltedBatch is a whole message as SGLang's ZmqEventPublisher encodes it,
// generated with msgspec from the structs in
// sglang/srt/disaggregation/kv_events.py:
// KVEventBatch(ts=1760000000.5, attn_dp_rank=0, events=[
//
//	BlockStored(block_hashes=[11, 12], parent_block_hash=None, token_ids=[1, 2, 3, 4],
//	  block_size=2, lora_id=None, medium="GPU", cache_salt="tenant-a"),
//
// ])
const sglangSaltedBatch = "93cb41da39de002000009188a474797065ab426c6f636b53746f726564ac626c6f636b5f686173686573920b0cb1706172656e745f626c6f636b5f68617368c0a9746f6b656e5f6964739401020304aa626c6f636b5f73697a6502a76c6f72615f6964c0a66d656469756da3475055aa63616368655f73616c74a874656e616e742d6100"

func TestDecodeSGLangCacheSalt(t *testing.T) {
	ev := requireSingleBlockStored(t, decodeHex(t, sglangSaltedBatch))
	require.NotNil(t, ev.CacheSalt)
	assert.Equal(t, "tenant-a", *ev.CacheSalt)
	assert.Equal(t, []int64{11, 12}, ev.BlockHashes)
	assert.Len(t, ev.TokenIDs, 2)
}

// Array-encoded events have no position for cache_salt, so it stays unset
// whatever their length.
func TestDecodeArrayEventHasNoCacheSalt(t *testing.T) {
	for _, fixture := range []string{legacyArrayHybrid, legacyArrayShort} {
		ev := requireSingleBlockStored(t, decodeHex(t, fixture))
		assert.Nil(t, ev.CacheSalt)
	}
}

func TestDecodeVLLMMapEventHasNoCacheSalt(t *testing.T) {
	assert.Nil(t, requireSingleBlockStored(t, decodeHex(t, vllmMapMaximal)).CacheSalt)
}
