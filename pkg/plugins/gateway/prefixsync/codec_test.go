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

import (
	"encoding/hex"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
)

var testConfig = hashConfig{seed: 7, blockSize: 128}

func TestPayloadFormat(t *testing.T) {
	payloads := encodeUpdates(testConfig, []prefixcacheindexer.PrefixUpdate{
		{Model: "m", Pod: "n/p", Seen: time.UnixMilli(300), Hashes: []uint64{1, math.MaxUint64}},
	}, 10)
	require.Len(t, payloads, 1)
	// Changing these bytes breaks syncing with released gateways: bump payloadVersion instead.
	assert.Equal(t, "01"+"0700000000000000"+"8001"+
		"016d"+"036e2f70"+"ac02"+"02"+"0100000000000000"+"ffffffffffffffff", hex.EncodeToString(payloads[0]))
}

func TestPayloadsSplitAndRoundTrip(t *testing.T) {
	seen := time.UnixMilli(1_700_000_000_123)
	updates := []prefixcacheindexer.PrefixUpdate{
		{Model: "a", Pod: "n/1", Seen: seen, Hashes: []uint64{1, 2, 3, 4, 5}},
		{Model: "a", Pod: "n/empty", Seen: seen},
		{Model: "", Pod: "n/2", Seen: seen, Hashes: []uint64{6}},
	}
	var sizes []int
	var got []prefixcacheindexer.PrefixUpdate
	for _, payload := range encodeUpdates(testConfig, updates, 2) {
		decoded, err := decodeUpdates(testConfig, payload)
		require.NoError(t, err)
		n := 0
		for _, u := range decoded {
			n += len(u.Hashes)
		}
		sizes = append(sizes, n)
		got = append(got, decoded...)
	}
	assert.Equal(t, []int{2, 2, 2}, sizes)
	assert.Equal(t, []prefixcacheindexer.PrefixUpdate{
		{Model: "a", Pod: "n/1", Seen: seen, Hashes: []uint64{1, 2}},
		{Model: "a", Pod: "n/1", Seen: seen, Hashes: []uint64{3, 4}},
		{Model: "a", Pod: "n/1", Seen: seen, Hashes: []uint64{5}},
		{Model: "", Pod: "n/2", Seen: seen, Hashes: []uint64{6}},
	}, got)
	assert.Empty(t, encodeUpdates(testConfig, nil, 2))
}

func TestDecodeRejectsUnusablePayloads(t *testing.T) {
	good := string(encodeUpdates(testConfig, []prefixcacheindexer.PrefixUpdate{
		{Model: "m", Pod: "p", Seen: time.UnixMilli(1), Hashes: []uint64{1}},
	}, 10)[0])
	for name, data := range map[string]string{
		"version": "\x02" + good[1:],
		"seed":    good[:1] + "\x08" + good[2:],
		"block":   good[:9] + "\x01" + good[11:],
	} {
		_, err := decodeUpdates(testConfig, []byte(data))
		assert.ErrorIs(t, err, errIncompatible, name)
	}
	const header = 11
	for n := range len(good) {
		if n == header {
			continue // a header without updates is valid
		}
		_, err := decodeUpdates(testConfig, []byte(good[:n]))
		assert.ErrorIs(t, err, errTruncated, "%d bytes", n)
	}
	_, err := decodeUpdates(testConfig, []byte(good[:len(good)-9]+"\xff\xff\xff\xff\xff\xff\xff\xff\xff\x01"))
	assert.ErrorIs(t, err, errTruncated, "huge count")
}

func FuzzDecodeUpdates(f *testing.F) {
	f.Add(string(encodeUpdates(testConfig, []prefixcacheindexer.PrefixUpdate{
		{Model: "m", Pod: "p", Seen: time.UnixMilli(1), Hashes: []uint64{1, 2}},
	}, 10)[0]))
	f.Fuzz(func(_ *testing.T, data string) {
		_, _ = decodeUpdates(testConfig, []byte(data)) // must not panic
	})
}

func TestPayloadByteLimitIncludesNames(t *testing.T) {
	var updates []prefixcacheindexer.PrefixUpdate
	for i := 0; i < 4096; i++ {
		updates = append(updates, prefixcacheindexer.PrefixUpdate{
			Model: "some-long-model-name", Pod: "namespace/pod-name", Seen: time.UnixMilli(123),
			Hashes: []uint64{uint64(i)},
		})
	}
	var decoded []prefixcacheindexer.PrefixUpdate
	for _, payload := range encodeUpdates(testConfig, updates, 4096) {
		require.LessOrEqual(t, len(payload), 32*1024)
		batch, err := decodeUpdates(testConfig, payload)
		require.NoError(t, err)
		decoded = append(decoded, batch...)
	}
	assert.Equal(t, updates, decoded)
}

func TestLargeGroupSpansBoundedPayloads(t *testing.T) {
	hashes := make([]uint64, 2*maxHashesPerEntry+5)
	for i := range hashes {
		hashes[i] = uint64(i)
	}
	update := prefixcacheindexer.PrefixUpdate{
		Model: "model", Pod: "namespace/pod", Seen: time.UnixMilli(456), Hashes: hashes,
	}
	payloads := encodeUpdates(testConfig, []prefixcacheindexer.PrefixUpdate{update}, maxHashesPerEntry)
	require.Len(t, payloads, 3)
	var got []uint64
	for _, payload := range payloads {
		require.LessOrEqual(t, len(payload), 32*1024)
		batch, err := decodeUpdates(testConfig, payload)
		require.NoError(t, err)
		require.Len(t, batch, 1)
		assert.Equal(t, update.Model, batch[0].Model)
		assert.Equal(t, update.Pod, batch[0].Pod)
		assert.Equal(t, update.Seen, batch[0].Seen)
		got = append(got, batch[0].Hashes...)
	}
	assert.Equal(t, hashes, got)
}
