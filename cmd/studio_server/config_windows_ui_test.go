package main

import (
	"path/filepath"
	"testing"
)

func TestValidWindowsUIMode(t *testing.T) {
	tests := map[string]bool{
		WindowsUIModeConsole:  true,
		WindowsUIModeTray:     true,
		WindowsUIModeHeadless: true,
		"invalid":             false,
		"":                    false,
	}

	for mode, expected := range tests {
		if actual := validWindowsUIMode(mode); actual != expected {
			t.Fatalf("validWindowsUIMode(%q) = %t, want %t", mode, actual, expected)
		}
	}
}

func TestLoadWindowsUIModeFromEnvironment(t *testing.T) {
	t.Setenv("WINDOWS_UI_MODE", " TRAY ")

	if mode := loadWindowsUIMode(); mode != WindowsUIModeTray {
		t.Fatalf("loadWindowsUIMode() = %q, want %q", mode, WindowsUIModeTray)
	}
}

func TestReadEnvBeforeLoadDefaultsUsesDataDirForDBs(t *testing.T) {
	tempDataDir := filepath.Join(t.TempDir(), "data")
	t.Setenv("DATA_DIR", tempDataDir)

	var cfg Config
	readEnv(&cfg)
	loadDefaults(&cfg)

	wantUsersDB := filepath.Join(tempDataDir, "studio_users.db")
	if cfg.StudioUsersDB != wantUsersDB {
		t.Fatalf("StudioUsersDB = %q, want %q", cfg.StudioUsersDB, wantUsersDB)
	}

	wantSessionDB := filepath.Join(tempDataDir, "sessions.db")
	if cfg.SessionDB != wantSessionDB {
		t.Fatalf("SessionDB = %q, want %q", cfg.SessionDB, wantSessionDB)
	}
}
