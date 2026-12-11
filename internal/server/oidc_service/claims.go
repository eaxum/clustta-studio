package oidc_service

import (
	"context"
	"errors"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// ErrUserInfoSubjectMismatch indicates the UserInfo subject differs from the ID token subject.
var ErrUserInfoSubjectMismatch = errors.New("userinfo subject mismatch")

// Claims holds standard OIDC identity and profile claims from ID tokens or UserInfo.
type Claims struct {
	Issuer            string `json:"iss"`
	Subject           string `json:"sub"`
	Email             string `json:"email"`
	EmailVerified     bool   `json:"email_verified"`
	GivenName         string `json:"given_name"`
	FamilyName        string `json:"family_name"`
	Name              string `json:"name"`
	PreferredUsername string `json:"preferred_username"`
	Nickname          string `json:"nickname"`
	Nonce             string `json:"nonce"`
}

// EnrichClaimsFromUserInfo fetches UserInfo claims when ID token email or name claims are incomplete.
func EnrichClaimsFromUserInfo(ctx context.Context, discovery *oidc.Provider, token *oauth2.Token, claims Claims) (Claims, error) {
	needsEmail := strings.TrimSpace(claims.Email) == "" || !claims.EmailVerified
	needsName := strings.TrimSpace(claims.GivenName) == "" && strings.TrimSpace(claims.Name) == ""
	if !needsEmail && !needsName {
		return claims, nil
	}

	userInfo, err := discovery.UserInfo(ctx, oauth2.StaticTokenSource(token))
	if err != nil {
		if !needsEmail {
			return claims, nil
		}
		return claims, err
	}
	if userInfo.Subject != "" && userInfo.Subject != claims.Subject {
		return claims, ErrUserInfoSubjectMismatch
	}

	var infoClaims Claims
	if err := userInfo.Claims(&infoClaims); err != nil {
		if !needsEmail {
			return claims, nil
		}
		return claims, err
	}
	return MergeClaims(claims, infoClaims), nil
}

// MergeClaims fills missing email, verification, and profile fields from UserInfo into ID token claims.
func MergeClaims(idClaims, infoClaims Claims) Claims {
	if strings.TrimSpace(idClaims.Email) == "" && strings.TrimSpace(infoClaims.Email) != "" {
		idClaims.Email = infoClaims.Email
		idClaims.EmailVerified = infoClaims.EmailVerified
	} else if strings.EqualFold(strings.TrimSpace(idClaims.Email), strings.TrimSpace(infoClaims.Email)) && infoClaims.EmailVerified {
		idClaims.EmailVerified = true
	}
	if strings.TrimSpace(idClaims.GivenName) == "" {
		idClaims.GivenName = infoClaims.GivenName
	}
	if strings.TrimSpace(idClaims.FamilyName) == "" {
		idClaims.FamilyName = infoClaims.FamilyName
	}
	if strings.TrimSpace(idClaims.Name) == "" {
		idClaims.Name = infoClaims.Name
	}
	if strings.TrimSpace(idClaims.PreferredUsername) == "" {
		idClaims.PreferredUsername = infoClaims.PreferredUsername
	}
	if strings.TrimSpace(idClaims.Nickname) == "" {
		idClaims.Nickname = infoClaims.Nickname
	}
	return idClaims
}

// DisplayNames resolves first and last display names from OIDC claims with safe fallbacks.
func DisplayNames(claims Claims) (string, string) {
	firstName, lastName := strings.TrimSpace(claims.GivenName), strings.TrimSpace(claims.FamilyName)
	if firstName == "" {
		parts := strings.Fields(claims.Name)
		if len(parts) > 0 {
			firstName = parts[0]
			lastName = strings.Join(parts[1:], " ")
		}
	}
	if firstName == "" {
		if nickname := strings.TrimSpace(claims.Nickname); nickname != "" {
			firstName = nickname
		} else if username := strings.TrimSpace(claims.PreferredUsername); username != "" {
			firstName = username
		}
	}
	if firstName == "" {
		firstName = "Studio"
	}
	if lastName == "" {
		lastName = "User"
	}
	return firstName, lastName
}
