package main

import (
	"clustta/internal/settings"
	"clustta/internal/utils"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/kelseyhightower/envconfig"
)

type Config struct {
	InstallationID    string `json:"installation_id" envconfig:"CLUSTTA_INSTALLATION_ID"`
	Host              string `json:"host" envconfig:"CLUSTTA_HOST"`
	Port              string `json:"port" envconfig:"CLUSTTA_PORT"`
	DataDir           string `json:"data_dir" envconfig:"DATA_DIR"`
	ProjectsDir       string `json:"projects_dir" envconfig:"PROJECTS_DIR"`
	SharedProjectsDir string `json:"shared_projects_dir" envconfig:"SHARED_PROJECTS_DIR"`
	StorageDir        string `json:"storage_dir" envconfig:"STORAGE_DIR"`
	ServerURL         string `json:"server_url" envconfig:"CLUSTTA_SERVER_URL"`
	ServerAltURL      string `json:"server_alt_url" envconfig:"CLUSTTA_SERVER_ALT_URL"`
	ServerName        string `json:"server_name" envconfig:"CLUSTTA_SERVER_NAME"`
	StudioAPIKey      string `json:"studio_api_key" envconfig:"CLUSTTA_STUDIO_API_KEY"`
	StudioUsersDB     string `json:"studio_users_db" envconfig:"STUDIO_USERS_DB"`
	SessionDB         string `json:"session_db" envconfig:"SESSION_DB"`
	Private           bool   `json:"private" envconfig:"PRIVATE"`
	SecureCookies     bool   `json:"secure_cookies" envconfig:"SECURE_COOKIES"`
	WindowsUIMode     string `json:"windows_ui_mode" envconfig:"WINDOWS_UI_MODE"`
	SMTPHost     string `json:"smtp_host" envconfig:"SMTP_HOST"`
	SMTPPort     int    `json:"smtp_port" envconfig:"SMTP_PORT"`
	SMTPTLSMode  string `json:"smtp_tls_mode" envconfig:"SMTP_TLS_MODE"`
	SMTPUser     string `json:"smtp_user" envconfig:"SMTP_USER"`
	SMTPPassword string `json:"smtp_password" envconfig:"SMTP_PASSWORD"`
	SMTPFrom     string `json:"smtp_from" envconfig:"SMTP_FROM"`
	SMTPFromName string `json:"smtp_from_name" envconfig:"SMTP_FROM_NAME"`
	SMTPEnabled  bool   `json:"smtp_enabled" envconfig:"SMTP_ENABLED"`
	// IntegrationSecretKey is the base64-encoded 32-byte AES-GCM master key
	// for encrypting integration credentials. Empty disables integrations.
	IntegrationSecretKey string `json:"integration_secret_key" envconfig:"INTEGRATION_SECRET_KEY"`
	AuthSecretKey        string `json:"auth_secret_key" envconfig:"AUTH_SECRET_KEY"`
	// IntegrationReconcileInterval overrides the default 30m reconcile cadence.
	IntegrationReconcileInterval string `json:"integration_reconcile_interval" envconfig:"INTEGRATION_RECONCILE_INTERVAL"`
	RegisteredAt                 string `json:"registered_at,omitempty"`
}

var CONFIG Config = Config{
	Private:       true,
	WindowsUIMode: WindowsUIModeConsole,
}

const (
	WindowsUIModeConsole  = "console"
	WindowsUIModeTray     = "tray"
	WindowsUIModeHeadless = "headless"
)

// configMutex serializes concurrent read-modify-write cycles on CONFIG/studio_config.json
// (e.g. admin-triggered renames hitting PUT /studio-info at the same time).
var configMutex sync.Mutex

func processError(err error) {
	fmt.Println(err)
	os.Exit(2)
}

func readFile(cfg *Config) {
	if utils.FileExists("studio_config.json") {
		f, err := os.Open("studio_config.json")
		if err != nil {
			processError(err)
		}
		defer f.Close()

		decoder := json.NewDecoder(f)
		err = decoder.Decode(cfg)
		if err != nil {
			processError(err)
		}
	} else {
		settingsPath, err := settings.GetSettingsPath()
		if err != nil {
			processError(err)
		}
		f, err := os.Open(settingsPath)
		if err != nil {
			processError(err)
		}
		defer f.Close()

		decoder := json.NewDecoder(f)
		err = decoder.Decode(cfg)
		if err != nil {
			processError(err)
		}

	}
}

func readEnv(cfg *Config) {
	err := envconfig.Process("", cfg)
	if err != nil {
		processError(err)
	}
}

func ensureWritableDir(dir string) error {
	if err := os.MkdirAll(dir, os.ModePerm); err != nil {
		return err
	}
	probe, err := os.CreateTemp(dir, ".clustta-write-check-*")
	if err != nil {
		return err
	}
	probePath := probe.Name()
	_ = probe.Close()
	_ = os.Remove(probePath)
	return nil
}

func loadDefaults(cfg *Config) {
	if cfg.Host == "" {
		cfg.Host = "0.0.0.0"
	}
	if cfg.Port == "" {
		cfg.Port = "7774"
	}
	if cfg.WindowsUIMode == "" {
		cfg.WindowsUIMode = WindowsUIModeConsole
	}

	homedir, err := os.UserHomeDir()
	if err != nil {
		processError(err)
	}
	defaultProjectsDir := filepath.Join(homedir, "clustta", "projects")
	defaultSharedProjectsDir := filepath.Join(homedir, "clustta", "shared_projects")
	defaultDataDir := filepath.Join(homedir, "clustta", "data")

	if cfg.DataDir == "" {
		cfg.DataDir = defaultDataDir
	}

	// Ensure data directory exists and is writable; fall back to defaultDataDir
	// if an explicit DATA_DIR (e.g., an unowned Docker bind mount) cannot be written.
	if err := ensureWritableDir(cfg.DataDir); err != nil {
		if cfg.DataDir != defaultDataDir {
			unwritableDir := cfg.DataDir
			log.Printf("Warning: DATA_DIR %q is not writable (%v); falling back to %q for studio databases. Fix host directory ownership/permissions to persist studio_users.db and sessions.db.", unwritableDir, err, defaultDataDir)
			cfg.DataDir = defaultDataDir
			if mkErr := os.MkdirAll(cfg.DataDir, os.ModePerm); mkErr != nil {
				processError(mkErr)
			}
			if cfg.StudioUsersDB == filepath.Join(unwritableDir, "studio_users.db") {
				cfg.StudioUsersDB = ""
			}
			if cfg.SessionDB == filepath.Join(unwritableDir, "sessions.db") {
				cfg.SessionDB = ""
			}
		} else {
			processError(err)
		}
	}

	if cfg.ProjectsDir == "" {
		cfg.ProjectsDir = defaultProjectsDir
	}
	if cfg.SharedProjectsDir == "" {
		cfg.SharedProjectsDir = defaultSharedProjectsDir
	}
	if cfg.StudioUsersDB == "" {
		cfg.StudioUsersDB = filepath.Join(cfg.DataDir, "studio_users.db")
	}
	if cfg.SessionDB == "" {
		cfg.SessionDB = filepath.Join(cfg.DataDir, "sessions.db")
	}
}

func validWindowsUIMode(mode string) bool {
	return mode == WindowsUIModeConsole || mode == WindowsUIModeTray || mode == WindowsUIModeHeadless
}

func loadWindowsUIMode() string {
	mode := WindowsUIModeConsole
	if utils.FileExists("studio_config.json") {
		file, err := os.Open("studio_config.json")
		if err == nil {
			defer file.Close()

			var startupConfig struct {
				WindowsUIMode string `json:"windows_ui_mode"`
			}
			if json.NewDecoder(file).Decode(&startupConfig) == nil && startupConfig.WindowsUIMode != "" {
				mode = startupConfig.WindowsUIMode
			}
		}
	}

	if environmentMode, exists := os.LookupEnv("WINDOWS_UI_MODE"); exists {
		mode = environmentMode
	}

	return strings.ToLower(strings.TrimSpace(mode))
}

// saveConfig writes the current config to studio_config.json
func saveConfig(cfg *Config) error {
	file, err := os.Create("studio_config.json")
	if err != nil {
		return fmt.Errorf("failed to create config file: %w", err)
	}
	defer file.Close()

	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(cfg); err != nil {
		return fmt.Errorf("failed to encode config: %w", err)
	}
	return nil
}
