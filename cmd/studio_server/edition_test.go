package main

import (
	"clustta/extensions"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestVersionHandlerReportsCommunityEdition(t *testing.T) {
	previousInstallationID := CONFIG.InstallationID
	CONFIG.InstallationID = "test-installation"
	defer func() { CONFIG.InstallationID = previousInstallationID }()

	request := httptest.NewRequest(http.MethodGet, "/version", nil)
	response := httptest.NewRecorder()

	VersionHandler(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
	}
	var body VersionResponse
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body.Capabilities.Edition != extensions.EditionCommunity {
		t.Fatalf("edition = %q, want %q", body.Capabilities.Edition, extensions.EditionCommunity)
	}
	if body.InstallationID != CONFIG.InstallationID {
		t.Fatalf("installation ID = %q, want %q", body.InstallationID, CONFIG.InstallationID)
	}
	if len(body.Capabilities.Features) != 0 {
		t.Fatalf("features = %v, want none", body.Capabilities.Features)
	}
}
