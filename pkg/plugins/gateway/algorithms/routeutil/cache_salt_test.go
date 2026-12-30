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

package routeutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/vllm-project/aibrix/pkg/types"
)

func TestRequestCacheSalt(t *testing.T) {
	assert.Equal(t, "", RequestCacheSalt(nil))

	for body, want := range map[string]string{
		`{"model":"m","cache_salt":"tenant-a","messages":[]}`:           "tenant-a",
		`{"model":"m","messages":[{"role":"user","content":"x"}]}`:      "",
		`{"model":"m","cache_salt":null}`:                               "",
		`{"model":"m","cache_salt":42}`:                                 "",
		`{"model":"m","metadata":{"cache_salt":"nested"}}`:              "",
		`{"model":"m","messages":[{"content":"\"cache_salt\":\"x\""}]}`: "",
		``: "",
	} {
		assert.Equal(t, want, RequestCacheSalt(&types.RoutingContext{ReqBody: []byte(body)}), body)
	}

	// Once the gateway has parsed the request, its answer stands and the body is not searched
	// again, also when that answer is that the request has no salt.
	for _, parsed := range []string{"tenant-a", ""} {
		ctx := &types.RoutingContext{CacheSalt: &parsed, ReqBody: []byte(`{"cache_salt":"from-body"}`)}
		assert.Equal(t, parsed, RequestCacheSalt(ctx))
	}
}
