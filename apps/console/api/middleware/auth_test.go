/*
Copyright 2025 The Aibrix Team.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package middleware

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func makeHS256JWT(t *testing.T, secret []byte, payload string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	body := base64.RawURLEncoding.EncodeToString([]byte(payload))
	signed := header + "." + body
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(signed))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return signed + "." + sig
}

func TestHMACKeySet(t *testing.T) {
	secret := []byte("client-secret-xyz")
	ks := &hmacKeySet{secret: secret}

	t.Run("valid signature", func(t *testing.T) {
		jwt := makeHS256JWT(t, secret, `{"sub":"u1"}`)
		payload, err := ks.VerifySignature(context.Background(), jwt)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(string(payload), `"sub":"u1"`) {
			t.Fatalf("unexpected payload: %s", payload)
		}
	})

	t.Run("wrong secret", func(t *testing.T) {
		jwt := makeHS256JWT(t, []byte("other-secret"), `{"sub":"u1"}`)
		if _, err := ks.VerifySignature(context.Background(), jwt); err == nil {
			t.Fatal("expected signature mismatch, got nil")
		}
	})

	t.Run("malformed jwt", func(t *testing.T) {
		if _, err := ks.VerifySignature(context.Background(), "not.a.jwt.at.all"); err == nil {
			t.Fatal("expected error")
		}
		if _, err := ks.VerifySignature(context.Background(), "abc"); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("tampered payload", func(t *testing.T) {
		jwt := makeHS256JWT(t, secret, `{"sub":"u1"}`)
		parts := strings.Split(jwt, ".")
		parts[1] = base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"attacker"}`))
		if _, err := ks.VerifySignature(context.Background(), strings.Join(parts, ".")); err == nil {
			t.Fatal("expected signature mismatch on tampered payload")
		}
	})
}

func TestResolveRoleByGroups(t *testing.T) {
	a := &AuthMiddleware{
		config:          AuthConfig{OIDCGroupsClaim: "groups"},
		oidcAdminGroups: parseAdminGroups("aibrix-admin, platform-ops"),
	}

	cases := []struct {
		name   string
		claims map[string]interface{}
		want   string
	}{
		{"no claim", map[string]interface{}{}, roleViewer},
		{"empty list", map[string]interface{}{"groups": []interface{}{}}, roleViewer},
		{"non-admin group", map[string]interface{}{"groups": []interface{}{"users"}}, roleViewer},
		{"single string admin", map[string]interface{}{"groups": "aibrix-admin"}, roleAdmin},
		{"array string admin", map[string]interface{}{"groups": []string{"users", "platform-ops"}}, roleAdmin},
		{"array iface admin", map[string]interface{}{"groups": []interface{}{"users", "aibrix-admin"}}, roleAdmin},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := a.resolveRole("", tc.claims); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}

	// With no admin groups configured, groups are ignored.
	noAdmins := &AuthMiddleware{config: AuthConfig{OIDCGroupsClaim: "groups"}}
	if got := noAdmins.resolveRole("", map[string]interface{}{"groups": []interface{}{"aibrix-admin"}}); got != roleViewer {
		t.Fatalf("got %q want %q", got, roleViewer)
	}
}

func TestResolveRoleCustomClaimName(t *testing.T) {
	a := &AuthMiddleware{
		config:          AuthConfig{OIDCGroupsClaim: "roles"},
		oidcAdminGroups: parseAdminGroups("admin"),
	}
	if got := a.resolveRole("", map[string]interface{}{"groups": []interface{}{"admin"}}); got != roleViewer {
		t.Fatalf("got %q want %q", got, roleViewer)
	}
	if got := a.resolveRole("", map[string]interface{}{"roles": []interface{}{"admin"}}); got != roleAdmin {
		t.Fatalf("got %q want %q", got, roleAdmin)
	}
}

func TestResolveRoleByEmail(t *testing.T) {
	a := &AuthMiddleware{
		config:          AuthConfig{OIDCGroupsClaim: "groups"},
		oidcAdminEmails: parseAdminEmails("Alice@Example.com, bob@example.com"),
	}

	t.Run("admin email exact", func(t *testing.T) {
		if got := a.resolveRole("bob@example.com", nil); got != roleAdmin {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("admin email case insensitive", func(t *testing.T) {
		if got := a.resolveRole("ALICE@EXAMPLE.COM", nil); got != roleAdmin {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("non-admin email", func(t *testing.T) {
		if got := a.resolveRole("eve@example.com", nil); got != roleViewer {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("empty email skips email check", func(t *testing.T) {
		if got := a.resolveRole("", nil); got != roleViewer {
			t.Fatalf("got %q", got)
		}
	})
}

func TestResolveRoleEmailOrGroups(t *testing.T) {
	// Both email and groups configured; either match grants admin.
	a := &AuthMiddleware{
		config:          AuthConfig{OIDCGroupsClaim: "groups"},
		oidcAdminGroups: parseAdminGroups("ops"),
		oidcAdminEmails: parseAdminEmails("alice@example.com"),
	}
	if got := a.resolveRole("alice@example.com", map[string]interface{}{"groups": []interface{}{"users"}}); got != roleAdmin {
		t.Fatalf("email path: got %q", got)
	}
	if got := a.resolveRole("eve@example.com", map[string]interface{}{"groups": []interface{}{"ops"}}); got != roleAdmin {
		t.Fatalf("groups path: got %q", got)
	}
	if got := a.resolveRole("eve@example.com", map[string]interface{}{"groups": []interface{}{"users"}}); got != roleViewer {
		t.Fatalf("neither: got %q", got)
	}
}

func TestHandlerEnforcesRole(t *testing.T) {
	a, err := NewAuthMiddleware(AuthConfig{
		Mode: authModeBasic, SessionSecret: "secret", BasicUsername: "admin", BasicPassword: "password",
	})
	if err != nil {
		t.Fatalf("NewAuthMiddleware: %v", err)
	}
	handler := a.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	tests := []struct {
		method, path  string
		viewerAllowed bool
	}{
		{http.MethodGet, "/api/v1/deployments", true},
		{http.MethodPost, "/api/v1/auth/logout", true},
		{http.MethodPost, "/api/v1/files/upload", true},
		{http.MethodPost, "/api/v1/jobs", true},
		{http.MethodPost, "/api/v1/jobs/job-1/cancel", true},
		{http.MethodPost, "/api/v1/playground/chat/completions", true},

		{http.MethodPost, "/api/v1/deployments", false},
		{http.MethodDelete, "/api/v1/deployments/d1", false},
		{http.MethodPost, "/api/v1/apikeys", false},
		{http.MethodDelete, "/api/v1/apikeys/k1", false},
		{http.MethodPost, "/api/v1/secrets", false},
		{http.MethodDelete, "/api/v1/secrets/s1", false},
		{http.MethodPost, "/api/v1/models", false},
		{http.MethodPost, "/api/v1/models/m1/deployment-templates", false},
		{http.MethodPut, "/api/v1/models/m1/deployment-templates/t1", false},
		{http.MethodDelete, "/api/v1/models/m1/deployment-templates/t1", false},
		{http.MethodPost, "/api/v1/injection/config", false},
		{http.MethodDelete, "/api/v1/injection/config", false},
		{http.MethodDelete, "/api/v1/jobs", false},
		{http.MethodPost, "/api/v1/jobs/a/b/cancel", false},
		{http.MethodPost, "/api/v1/not-listed", false},
	}
	for _, tt := range tests {
		for _, role := range []string{roleAdmin, roleViewer, ""} {
			t.Run(role+" "+tt.method+" "+tt.path, func(t *testing.T) {
				login := httptest.NewRecorder()
				req := httptest.NewRequest(tt.method, tt.path, nil)
				if err := a.setSessionCookie(login, req, &UserInfo{ID: "u1", Role: role}, ""); err != nil {
					t.Fatalf("setSessionCookie: %v", err)
				}
				for _, cookie := range login.Result().Cookies() {
					req.AddCookie(cookie)
				}
				want := http.StatusForbidden
				if role == roleAdmin || tt.viewerAllowed {
					want = http.StatusOK
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != want {
					t.Fatalf("got status %d want %d", rec.Code, want)
				}
			})
		}
	}
}

func TestBasicModeRequiresCredentials(t *testing.T) {
	tests := []struct {
		name, username, password string
		wantErr                  bool
	}{
		{"both unset", "", "", true},
		{"no username", "", "password", true},
		{"no password", "admin", "", true},
		{"both set", "admin", "password", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewAuthMiddleware(AuthConfig{
				Mode: authModeBasic, SessionSecret: "secret",
				BasicUsername: tt.username, BasicPassword: tt.password,
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("got error %v, want error %v", err, tt.wantErr)
			}
		})
	}
}
