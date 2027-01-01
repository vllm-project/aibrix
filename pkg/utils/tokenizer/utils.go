/*
Copyright 2025 The Aibrix Team.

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

package tokenizer

import (
	"encoding/binary"
)

// IntToByteArray converts int array to byte array in BigEndian format
func IntToByteArray(intArray []int) []byte {
	// Pre-allocate buffer for better performance
	buf := make([]byte, len(intArray)*4)
	for i, num := range intArray {
		binary.BigEndian.PutUint32(buf[i*4:], uint32(num))
	}
	return buf
}

// ByteArrayToUint32 decodes a byte array written by IntToByteArray back to token
// ids. A trailing partial id is dropped.
func ByteArrayToUint32(buf []byte) []uint32 {
	ids := make([]uint32, len(buf)/4)
	for i := range ids {
		ids[i] = binary.BigEndian.Uint32(buf[i*4:])
	}
	return ids
}
