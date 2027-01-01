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
	"bytes"

	"github.com/bytedance/sonic"
	"github.com/vllm-project/aibrix/pkg/types"
)

// RequestCacheSalt returns the request's cache_salt, or "" when it has none.
// When the gateway has already parsed the request body (ctx.CacheSalt != nil),
// the cached value is returned directly without re-scanning ctx.ReqBody.
func RequestCacheSalt(ctx *types.RoutingContext) string {
	if ctx == nil {
		return ""
	}
	if ctx.CacheSalt != nil {
		return *ctx.CacheSalt
	}
	return bodyCacheSalt(ctx.ReqBody)
}

// bodyCacheSalt returns the top-level "cache_salt" string of a request body,
// or "" when it has none.
func bodyCacheSalt(body []byte) string {
	if len(body) == 0 || !bytes.Contains(body, []byte(`"cache_salt"`)) {
		return ""
	}
	node, err := sonic.Get(body, "cache_salt")
	if err != nil {
		return ""
	}
	salt, err := node.StrictString()
	if err != nil {
		return ""
	}
	return salt
}
