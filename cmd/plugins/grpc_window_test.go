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

package main

import (
	"math"
	"strconv"
	"testing"
)

func TestReceiveWindowConfig(t *testing.T) {
	for _, tc := range []struct {
		key      string
		fallback int32
	}{
		{envGRPCInitialWindowSizeBytes, 4 << 20},
		{envGRPCInitialConnWindowSizeBytes, 16 << 20},
	} {
		for _, v := range []string{"", "bad", "-1", "1", "65534", "2147483648", "9999999999999999999999"} {
			t.Setenv(tc.key, v)
			if got := grpcWindowSize(tc.key, tc.fallback); got != tc.fallback {
				t.Fatalf("%s=%s got %d", tc.key, v, got)
			}
		}
		for _, v := range []int32{0, 65535, 65536, 2 << 20, math.MaxInt32} {
			t.Setenv(tc.key, strconv.Itoa(int(v)))
			if got := grpcWindowSize(tc.key, tc.fallback); got != v {
				t.Fatalf("%s=%d got %d", tc.key, v, got)
			}
		}
	}
}
