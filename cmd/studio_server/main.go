package main

import (
	"clustta/extensions"
	"clustta/internal/chunk_service"
	"clustta/internal/constants"
	"clustta/internal/cryptoutil"
	"clustta/internal/integration_listener"
	"clustta/internal/repository"
	"clustta/internal/server/models"
	"clustta/internal/server/session_service"
	"clustta/internal/server/user_service"
	"clustta/internal/settings"
	"clustta/internal/studio_users_service"
	"clustta/internal/utils"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/mattn/go-sqlite3"
)

// Version is set at build time via -ldflags "-X main.Version=x.x.x"
var Version = "dev"

// DesktopMode is set at build time for production Windows builds.
// When "true", enables chdir to exe directory and file logging.
var DesktopMode string

var Users = map[string]models.StudioUserInfo{}

// exeDir returns the directory containing the running executable.
func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

// createDefaultAdmin creates a default admin user if no users exist in the database.
func createDefaultAdmin(dbPath string) error {
	db, err := sqlx.Open("sqlite3", dbPath)
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	defer db.Close()

	var userCount int
	err = db.QueryRow("SELECT COUNT(*) FROM user").Scan(&userCount)
	if err != nil {
		return fmt.Errorf("failed to count users: %w", err)
	}
	if userCount > 0 {
		return nil
	}

	tx, err := db.Beginx()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	createdUser, err := user_service.CreateUser(tx, "", "Admin", "User", "admin", "admin@email.com", "password")
	if err != nil {
		return fmt.Errorf("failed to create default admin: %w", err)
	}

	err = user_service.ActivateUser(tx, createdUser.Id)
	if err != nil {
		return fmt.Errorf("failed to activate default admin: %w", err)
	}

	adminRole, err := studio_users_service.GetOrCreateRole(tx, "admin")
	if err != nil {
		return fmt.Errorf("failed to get admin role: %w", err)
	}

	_, err = tx.Exec("UPDATE user SET role_id = ? WHERE id = ?", adminRole.Id, createdUser.Id)
	if err != nil {
		return fmt.Errorf("failed to assign admin role: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	log.Println("Default admin user created (admin@email.com)")
	return nil
}

func GetUsers() error {
	users, err := GetStudioUsers()
	if err != nil {
		println(err.Error())
		return err
	}
	for _, user := range users {
		Users[user.Id] = user
	}
	return nil
}
func main() {
	prepareDesktop()
	windowsUIMode := loadWindowsUIMode()
	initDesktop(windowsUIMode)

	log.Printf("Clustta Studio v%s starting...", Version)

	//get first argument
	if len(os.Args) < 2 {
		println("must provide studio or personal argument")
		return
	}

	serverType := os.Args[1]
	if serverType != "studio" && serverType != "personal" {
		println("must provide studio or personal argument")
		return
	}

	// Wrap the server startup in the system tray (Windows) or run directly (other platforms)
	runWithTray(windowsUIMode, func() {
		startServer(serverType)
	})
}

// startServer contains all server initialization and run logic.
func startServer(serverType string) {
	if err := settings.InitializeServer(); err != nil {
		log.Fatalf("Failed to initialize server: %v", err)
	}

	if serverType == "studio" {
		if !utils.FileExists("studio_config.json") {
			readEnv(&CONFIG)
			loadDefaults(&CONFIG)

			file, err := os.Create("studio_config.json")
			if err != nil {
				fmt.Println("Error creating file:", err)
				return
			}
			defer file.Close()

			// Encode the struct to JSON and write to the file
			encoder := json.NewEncoder(file)
			encoder.SetIndent("", "  ") // Optional: Pretty-print with indentation
			if err := encoder.Encode(CONFIG); err != nil {
				fmt.Println("Error encoding JSON to file:", err)
				return
			}

			fmt.Println("Default settings written to studio_config.json")
		}
	}

	if settings.IsServer() {
		log.Println("Running as server")
	}

	readFile(&CONFIG)
	readEnv(&CONFIG)

	// Private mode doesn't require API key or server name (no global server connection)
	if serverType == "studio" && !CONFIG.Private {
		if CONFIG.StudioAPIKey == "" {
			println("must provide studio api key (or set PRIVATE=true for private mode)")
			return
		}
		if CONFIG.ServerName == "" {
			println("must provide studio name (or set PRIVATE=true for private mode)")
			return
		}
	}

	loadDefaults(&CONFIG)
	configChanged := false
	if CONFIG.InstallationID == "" {
		CONFIG.InstallationID = uuid.NewString()
		configChanged = true
	}
	if CONFIG.AuthSecretKey == "" {
		authKey := make([]byte, cryptoutil.KeySize)
		if _, err := rand.Read(authKey); err != nil {
			log.Fatalf("Failed to generate authentication secret key: %v", err)
		}
		CONFIG.AuthSecretKey = base64.StdEncoding.EncodeToString(authKey)
		configChanged = true
	}
	if configChanged && serverType == "studio" {
		if err := saveConfig(&CONFIG); err != nil {
			log.Fatalf("Failed to persist Studio configuration: %v", err)
		}
	}
	log.Printf("Studio installation ID: %s", CONFIG.InstallationID)
	if err := chunk_service.ConfigureProjectStorage(CONFIG.StorageDir); err != nil {
		log.Printf("Warning: Deflated storage unavailable: %v", err)
	}

	// Set private mode globals for internal packages
	constants.PrivateMode = CONFIG.Private
	constants.StudioUsersDBPath = CONFIG.StudioUsersDB

	// Initialize studio users database early (needed for private mode user lookup)
	if err := studio_users_service.InitDB(CONFIG.StudioUsersDB); err != nil {
		log.Fatalf("Failed to initialize studio users database: %v", err)
	}

	// Create default admin user if no users exist
	if err := createDefaultAdmin(CONFIG.StudioUsersDB); err != nil {
		log.Printf("Warning: Could not create default admin: %v", err)
	}

	// Only register with global server if not in private mode
	var err error
	if !CONFIG.Private {
		err = UpdateStudioUrl()
		if err != nil {
			if IsNetworkError(err) && CONFIG.RegisteredAt != "" {
				// Already registered, network temporarily unavailable - continue with warning
				log.Printf("Warning: Could not connect to global server (network error), but studio is already registered. Continuing in offline mode...")
			} else if IsNetworkError(err) {
				// First-time registration requires network
				log.Fatalf("Failed to register studio: %v (network connectivity required for first-time registration)", err)
			} else {
				// API error (invalid credentials, studio not found, etc.) - always fail
				log.Fatalf("Failed to register studio: %v", err)
			}
		} else {
			// Success - save registration timestamp if not already set
			if CONFIG.RegisteredAt == "" {
				CONFIG.RegisteredAt = time.Now().UTC().Format(time.RFC3339)
				if saveErr := saveConfig(&CONFIG); saveErr != nil {
					log.Printf("Warning: Could not save registration timestamp: %v", saveErr)
				} else {
					log.Println("Studio registered successfully")
				}
			}
		}
	} else {
		log.Println("Running in PRIVATE mode - no connection to global server")
	}

	err = GetUsers()
	if err != nil {
		if IsNetworkError(err) && CONFIG.RegisteredAt != "" {
			log.Printf("Warning: Could not fetch users (network error). Starting with empty user list — background sync will retry every 5s...")
		} else {
			log.Fatalf("Failed to fetch users: %v", err)
		}
	}

	// Read the directory
	projectFolder := CONFIG.ProjectsDir
	extension := "clst"

	// Ensure projects directory exists
	if err := os.MkdirAll(projectFolder, os.ModePerm); err != nil {
		println("Failed to create projects directory:", err.Error())
		return
	}

	entries, err := os.ReadDir(projectFolder)
	if err != nil {
		println(err.Error())
		return
	}

	// Iterate over the directory entries
	projectCount := 0
	for _, entry := range entries {
		// Check if the entry is a file and has the specified extension
		if !entry.IsDir() && strings.EqualFold(filepath.Ext(entry.Name()), "."+extension) {
			projectCount++
			projectPath := filepath.Join(projectFolder, entry.Name())
			log.Printf("Checking project %q...", entry.Name())

			err := repository.UpdateProject(projectPath)
			if err != nil {
				log.Printf("Skipping invalid project %q: %v", projectPath, err)
				continue
			}
			if err := chunk_service.RecoverInterruptedStorageConversion(projectPath); err != nil {
				log.Printf("Failed to recover storage conversion for %q: %v", projectPath, err)
			}
		}
	}
	log.Printf("Finished checking %d project(s)", projectCount)
	if studioUsersDBPath() != "" {
		if err := backfillStudioProjectRegistry(projectFolder); err != nil {
			log.Printf("Warning: Failed to backfill studio project registry: %v", err)
		}
	}

	go func() {
		for {
			time.Sleep(5 * time.Second)
			if err := GetUsers(); err != nil {
				log.Printf("Error running GetUsers: %v", err)
			}
		}
	}()

	var newConfig Config = Config{}
	// Only run URL update goroutine if not in private mode
	if !CONFIG.Private {
		go func() {
			for {
				time.Sleep(5 * time.Second)
				readFile(&newConfig)
				readEnv(&newConfig)
				if newConfig.ServerURL != CONFIG.ServerURL || newConfig.ServerAltURL != CONFIG.ServerAltURL {
					CONFIG.ServerAltURL = newConfig.ServerAltURL
					CONFIG.ServerURL = newConfig.ServerURL
					err = UpdateStudioUrl()
					if err != nil {
						log.Printf("Error Updating ServerUrl: %v", err)
					}
					log.Printf("Server URL updated to %s", CONFIG.ServerURL)
					log.Printf("Server Alt URL updated to %s", CONFIG.ServerAltURL)
				}
			}
		}()
	}

	// Initialize session database
	sessionDb, err := session_service.OpenDB(CONFIG.SessionDB)
	if err != nil {
		log.Fatalf("Failed to initialize session database: %v", err)
	}
	defer sessionDb.Close()

	// Initialize session manager
	InitSessionManager(sessionDb, CONFIG.SecureCookies)

	// Initialize email service (env vars take precedence over DB config)
	if err := initMailService(); err != nil {
		log.Printf("Warning: Could not initialize mail service: %v", err)
	}
	if strings.TrimSpace(CONFIG.StudioUsersDB) != "" {
		startStudioDashboardRetentionWorker(context.Background())
	}

	if err := studioExtension.Initialize(context.Background(), extensions.Environment{
		InstallationID: CONFIG.InstallationID,
		DataDir:        CONFIG.DataDir,
		ProjectsDir:    CONFIG.ProjectsDir,
		ServerType:     serverType,
	}); err != nil {
		log.Fatalf("Failed to initialize %s extension: %v", studioExtension.Snapshot().Edition, err)
	}

	// Start the integration listener manager when an encryption key is set.
	if CONFIG.IntegrationSecretKey != "" {
		masterKey, keyErr := cryptoutil.DecodeKey(CONFIG.IntegrationSecretKey)
		if keyErr != nil {
			log.Printf("Warning: INTEGRATION_SECRET_KEY is invalid: %v (integrations disabled)", keyErr)
		} else {
			usersDb, dbErr := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
			if dbErr != nil {
				log.Printf("Warning: could not open studio users DB for integrations: %v", dbErr)
			} else {
				if d, parseErr := time.ParseDuration(CONFIG.IntegrationReconcileInterval); parseErr == nil {
					integration_listener.SetReconcileInterval(d)
				}
				ListenerManager = integration_listener.NewManager(usersDb, masterKey, CONFIG.ProjectsDir)
				go ListenerManager.StartAll(context.Background())
				defer ListenerManager.StopAll()
				defer usersDb.Close()
			}
		}
	}

	addr := fmt.Sprintf("%s:%s", CONFIG.Host, CONFIG.Port)
	server := NewAPIServer(addr)
	err = server.Run()
	println(err.Error())
}
