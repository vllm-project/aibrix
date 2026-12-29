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
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"k8s.io/klog/v2"
)

// A payload is a header followed by updates until its end. Integers are uvarints unless noted.
//
//	header: version byte | hash seed, 8 bytes | block size
//	update: model length, model | pod length, pod | seen in Unix ms | hash count | hashes, 8 bytes each
//
// Fixed-width integers are little-endian.
const (
	payloadVersion  = 1
	maxPayloadBytes = 32 * 1024
)

var (
	errTruncated = errors.New("truncated payload")
	// errIncompatible marks a payload from a gateway whose hashes this one cannot use.
	errIncompatible = errors.New("incompatible payload")
)

// hashConfig identifies which hashes are comparable.
type hashConfig struct {
	seed      uint64
	blockSize uint64
}

// Each payload includes its configuration and each group repeats its names.
// Count both against the byte limit, including when a group spans payloads.
func encodeUpdates(cfg hashConfig, updates []prefixcacheindexer.PrefixUpdate, maxHashes int) [][]byte {
	header := binary.LittleEndian.AppendUint64([]byte{payloadVersion}, cfg.seed)
	header = binary.AppendUvarint(header, cfg.blockSize)
	var payloads [][]byte
	var buf, group []byte
	room := 0
	for _, u := range updates {
		group = appendString(group[:0], u.Model)
		group = appendString(group, u.Pod)
		group = binary.AppendUvarint(group, uint64(u.Seen.UnixMilli()))
		// Even a payload containing only hashes holds fewer than 2^14 of them.
		overhead := len(group) + 2
		if len(header)+overhead+8 > maxPayloadBytes {
			klog.Warningf("prefix cache sync skipping oversized model and pod names (%d bytes)", len(group))
			continue
		}
		for hashes := u.Hashes; len(hashes) > 0; {
			if room == 0 || len(buf)+overhead+8 > maxPayloadBytes {
				if len(buf) > 0 {
					payloads = append(payloads, buf)
				}
				buf = append([]byte(nil), header...)
				room = maxHashes
			}
			n := min(room, len(hashes), (maxPayloadBytes-len(buf)-overhead)/8)
			buf = append(buf, group...)
			buf = binary.AppendUvarint(buf, uint64(n))
			for _, hash := range hashes[:n] {
				buf = binary.LittleEndian.AppendUint64(buf, hash)
			}
			hashes = hashes[n:]
			room -= n
		}
	}
	if len(buf) > 0 {
		payloads = append(payloads, buf)
	}
	return payloads
}

// decodeUpdates returns the updates of a payload, or errIncompatible if it was written with
// another payload version or hash configuration.
func decodeUpdates(cfg hashConfig, data []byte) ([]prefixcacheindexer.PrefixUpdate, error) {
	r := reader{data: data}
	version := r.bytes(1)
	if r.err != nil {
		return nil, r.err
	}
	if version[0] != payloadVersion {
		return nil, fmt.Errorf("%w: version %d, want %d", errIncompatible, version[0], payloadVersion)
	}
	got := hashConfig{seed: r.uint64(), blockSize: r.uvarint()}
	if r.err != nil {
		return nil, r.err
	}
	if got != cfg {
		return nil, fmt.Errorf("%w: hash seed %d and block size %d, want %d and %d",
			errIncompatible, got.seed, got.blockSize, cfg.seed, cfg.blockSize)
	}
	var updates []prefixcacheindexer.PrefixUpdate
	for len(r.data) > 0 {
		u := prefixcacheindexer.PrefixUpdate{Model: r.string(), Pod: r.string()}
		u.Seen = time.UnixMilli(int64(r.uvarint()))
		count := r.uvarint()
		// Check before allocating: the count may be corrupt.
		if r.err != nil || count > uint64(len(r.data)/8) {
			return nil, errTruncated
		}
		u.Hashes = make([]uint64, count)
		for i := range u.Hashes {
			u.Hashes[i] = r.uint64()
		}
		updates = append(updates, u)
	}
	return updates, nil
}

func appendString(buf []byte, s string) []byte {
	return append(binary.AppendUvarint(buf, uint64(len(s))), s...)
}

// reader consumes data. After the first error, every read returns a zero value.
type reader struct {
	data []byte
	err  error
}

func (r *reader) bytes(n uint64) []byte {
	if r.err != nil || n > uint64(len(r.data)) {
		r.err = errTruncated
		return nil
	}
	b := r.data[:n]
	r.data = r.data[n:]
	return b
}

func (r *reader) uvarint() uint64 {
	v, n := binary.Uvarint(r.data)
	if r.err != nil || n <= 0 {
		r.err = errTruncated
		return 0
	}
	r.data = r.data[n:]
	return v
}

func (r *reader) uint64() uint64 {
	b := r.bytes(8)
	if b == nil {
		return 0
	}
	return binary.LittleEndian.Uint64(b)
}

func (r *reader) string() string {
	return string(r.bytes(r.uvarint()))
}
