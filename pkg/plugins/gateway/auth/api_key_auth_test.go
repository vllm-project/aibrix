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

package auth

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadAPIKeyAuthConfigFromEnv(t *testing.T) {
	t.Setenv(envAuthBearerToken, "token-a")

	cfg := LoadAPIKeyAuthConfig()

	assert.Equal(t, "token-a", cfg.Token)
}

func TestExtractBearerToken(t *testing.T) {
	token, ok := extractBearerToken("Bearer token-a")
	require.True(t, ok)
	assert.Equal(t, "token-a", token)

	_, ok = extractBearerToken("token-a")
	assert.False(t, ok)
}

func TestIsAuthorized(t *testing.T) {
	cfg := &APIKeyAuthConfig{Token: "token-a"}

	tests := []struct {
		name   string
		header string
		want   bool
	}{
		{name: "matching token", header: "Bearer token-a", want: true},
		{name: "scheme is case-insensitive", header: "bearer token-a", want: true},
		{name: "surrounding whitespace", header: "  Bearer   token-a  ", want: true},
		{name: "wrong token", header: "Bearer token-b", want: false},
		{name: "token prefix", header: "Bearer token", want: false},
		{name: "missing scheme", header: "token-a", want: false},
		{name: "other scheme", header: "Basic token-a", want: false},
		{name: "scheme only", header: "Bearer ", want: false},
		{name: "empty header", header: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, cfg.IsAuthorized(tt.header))
		})
	}
}

// An empty configured token must never authorize a request. The gateway only
// checks the key when a token is set, but IsAuthorized itself fails closed so
// a caller that skips that check cannot let every request through.
func TestIsAuthorizedFailsClosedWithoutToken(t *testing.T) {
	t.Setenv(envAuthBearerToken, "   ")
	cfg := LoadAPIKeyAuthConfig()
	require.Empty(t, cfg.Token)

	for _, header := range []string{"", "Bearer ", "Bearer", "Bearer token-a"} {
		assert.False(t, cfg.IsAuthorized(header), "header %q", header)
	}
}
