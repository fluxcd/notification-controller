/*
Copyright 2026 The Flux authors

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

package server

import (
	"context"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/onsi/gomega"
)

func TestAuthenticateGCRRequestInvalidAuthorization(t *testing.T) {
	tests := []struct {
		name        string
		bearer      string
		errContains string
	}{
		{
			name:        "missing authorization header",
			bearer:      "",
			errContains: "the Authorization header is missing or malformed",
		},
		{
			name:        "incorrect authorization scheme",
			bearer:      "Basic token",
			errContains: "the Authorization header is missing or malformed",
		},
		{
			name:        "missing bearer separator",
			bearer:      "Bearer",
			errContains: "the Authorization header is missing or malformed",
		},
		{
			name:        "empty bearer token",
			bearer:      "Bearer ",
			errContains: "invalid ID token",
		},
		{
			name:        "malformed JWT",
			bearer:      "Bearer not-a-jwt",
			errContains: "invalid ID token",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := gomega.NewWithT(t)

			err := authenticateGCRRequest(
				context.Background(),
				tt.bearer,
				"receiver@example.com",
				"flux",
			)

			g.Expect(err).To(gomega.HaveOccurred())
			g.Expect(err.Error()).To(
				gomega.ContainSubstring(tt.errContains),
			)
		})
	}
}

func TestAuthenticateGCRRequestInvalidTokenClaims(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name        string
		audience    string
		expires     time.Time
		errContains string
	}{
		{
			name:        "incorrect audience",
			audience:    "wrong-audience",
			expires:     now.Add(time.Hour),
			errContains: "audience is 'wrong-audience', want 'flux'",
		},
		{
			name:        "expired token",
			audience:    "flux",
			expires:     now.Add(-time.Hour),
			errContains: "token expired",
		},
		{
			name:        "unsupported signing algorithm",
			audience:    "flux",
			expires:     now.Add(time.Hour),
			errContains: "expected JWT signed with RS256 or ES256",
		},
		{
			name:        "missing audience claim",
			expires:     now.Add(time.Hour),
			errContains: "audience is '<unknown>', want 'flux'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := gomega.NewWithT(t)

			claims := jwt.MapClaims{
				"iss":            "https://accounts.google.com",
				"exp":            tt.expires.Unix(),
				"iat":            now.Add(-2 * time.Hour).Unix(),
				"email":          "receiver@example.com",
				"email_verified": true,
			}

			if tt.audience != "" {
				claims["aud"] = tt.audience
			}

			token := jwt.NewWithClaims(
				jwt.SigningMethodHS256,
				claims,
			)

			signedToken, err := token.SignedString(
				[]byte("test-only-signing-key"),
			)
			g.Expect(err).NotTo(gomega.HaveOccurred())

			err = authenticateGCRRequest(
				context.Background(),
				"Bearer "+signedToken,
				"receiver@example.com",
				"flux",
			)

			g.Expect(err).To(gomega.HaveOccurred())
			g.Expect(err.Error()).To(
				gomega.ContainSubstring("invalid ID token"),
			)
			g.Expect(err.Error()).To(
				gomega.ContainSubstring(tt.errContains),
			)
		})
	}
}
