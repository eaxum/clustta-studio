package oidc_service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func TestMergeOIDCClaims(t *testing.T) {
	t.Run("fills missing email, verification, and profile from userinfo", func(t *testing.T) {
		idClaims := Claims{
			Subject: "user-123",
		}
		infoClaims := Claims{
			Subject:           "user-123",
			Email:             "artist@example.com",
			EmailVerified:     true,
			PreferredUsername: "artist",
			Nickname:          "Artist",
		}

		merged := MergeClaims(idClaims, infoClaims)
		require.Equal(t, "artist@example.com", merged.Email)
		require.True(t, merged.EmailVerified)
		require.Equal(t, "artist", merged.PreferredUsername)
		require.Equal(t, "Artist", merged.Nickname)
	})

	t.Run("verifies matching email from userinfo when id token leaves email_verified false", func(t *testing.T) {
		idClaims := Claims{
			Subject: "user-123",
			Email:   "Artist@Example.com",
		}
		infoClaims := Claims{
			Subject:       "user-123",
			Email:         "artist@example.com",
			EmailVerified: true,
		}

		merged := MergeClaims(idClaims, infoClaims)
		require.Equal(t, "Artist@Example.com", merged.Email)
		require.True(t, merged.EmailVerified)
	})

	t.Run("preserves existing id token values and does not verify mismatched email", func(t *testing.T) {
		idClaims := Claims{
			Subject:       "user-123",
			Email:         "primary@example.com",
			EmailVerified: false,
			GivenName:     "Ada",
			FamilyName:    "Lovelace",
		}
		infoClaims := Claims{
			Subject:       "user-123",
			Email:         "other@example.com",
			EmailVerified: true,
			GivenName:     "Grace",
			FamilyName:    "Hopper",
			Name:          "Grace Hopper",
		}

		merged := MergeClaims(idClaims, infoClaims)
		require.Equal(t, "primary@example.com", merged.Email)
		require.False(t, merged.EmailVerified)
		require.Equal(t, "Ada", merged.GivenName)
		require.Equal(t, "Lovelace", merged.FamilyName)
		require.Equal(t, "Grace Hopper", merged.Name)
	})
}

func TestOIDCNames(t *testing.T) {
	first, last := DisplayNames(Claims{GivenName: "Ada", FamilyName: "Lovelace"})
	require.Equal(t, "Ada", first)
	require.Equal(t, "Lovelace", last)

	first, last = DisplayNames(Claims{Name: "Ada Byron Lovelace"})
	require.Equal(t, "Ada", first)
	require.Equal(t, "Byron Lovelace", last)

	first, last = DisplayNames(Claims{Nickname: "ada_nick", PreferredUsername: "ada_user"})
	require.Equal(t, "ada_nick", first)
	require.Equal(t, "User", last)

	first, last = DisplayNames(Claims{PreferredUsername: "discord_handle"})
	require.Equal(t, "discord_handle", first)
	require.Equal(t, "User", last)

	first, last = DisplayNames(Claims{})
	require.Equal(t, "Studio", first)
	require.Equal(t, "User", last)
}

func TestEnrichClaimsFromUserInfo(t *testing.T) {
	var userInfoPayload map[string]any
	var srv *httptest.Server

	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 srv.URL,
			"authorization_endpoint": srv.URL + "/authorize",
			"token_endpoint":         srv.URL + "/token",
			"userinfo_endpoint":      srv.URL + "/userinfo",
			"jwks_uri":               srv.URL + "/keys",
		})
	})
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-access-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(userInfoPayload)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	provider, err := oidc.NewProvider(context.Background(), srv.URL)
	require.NoError(t, err)

	token := &oauth2.Token{AccessToken: "test-access-token"}

	t.Run("enriches minimal id token claims from userinfo", func(t *testing.T) {
		userInfoPayload = map[string]any{
			"sub":                "discord-user-1",
			"email":              "artist@studio.test",
			"email_verified":     true,
			"preferred_username": "studio_artist",
		}

		enriched, enrichErr := EnrichClaimsFromUserInfo(context.Background(), provider, token, Claims{
			Subject: "discord-user-1",
		})
		require.NoError(t, enrichErr)
		require.Equal(t, "artist@studio.test", enriched.Email)
		require.True(t, enriched.EmailVerified)
		require.Equal(t, "studio_artist", enriched.PreferredUsername)
	})

	t.Run("rejects mismatched userinfo subject", func(t *testing.T) {
		userInfoPayload = map[string]any{
			"sub":            "someone-else",
			"email":          "attacker@studio.test",
			"email_verified": true,
		}

		enriched, enrichErr := EnrichClaimsFromUserInfo(context.Background(), provider, token, Claims{
			Subject: "discord-user-1",
		})
		require.ErrorIs(t, enrichErr, ErrUserInfoSubjectMismatch)
		require.Empty(t, enriched.Email)
		require.False(t, enriched.EmailVerified)
	})
}
