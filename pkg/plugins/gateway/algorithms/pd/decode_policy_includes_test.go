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

package pd

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDecodePolicyIncludes(t *testing.T) {
	single, _, _ := ResolveDecodePolicy("cache_load")
	assert.True(t, DecodePolicyIncludes(single, DecodePolicyCacheLoad))

	list, _, unknown := ResolveDecodePolicy("cache_load:2,least_request:1")
	assert.False(t, unknown)
	assert.NotEqual(t, DecodePolicyCacheLoad, list.Name())
	assert.True(t, DecodePolicyIncludes(list, DecodePolicyCacheLoad))

	other, _, _ := ResolveDecodePolicy("load_balance:1,least_request:1")
	assert.False(t, DecodePolicyIncludes(other, DecodePolicyCacheLoad))
	assert.False(t, DecodePolicyIncludes(nil, DecodePolicyCacheLoad))
}
