package main

import (
	"clustta/internal/chunk_service"
	"clustta/internal/compatibility"
	"clustta/internal/utils"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/rs/cors"
)

type APIServer struct {
	addr string
}

func NewAPIServer(addr string) *APIServer {
	return &APIServer{
		addr: addr,
	}
}

type loggingResponseWriter struct {
	http.ResponseWriter
	statusCode int
}

func NewLoggingResponseWriter(w http.ResponseWriter) *loggingResponseWriter {
	return &loggingResponseWriter{w, http.StatusOK}
}

func (lrw *loggingResponseWriter) WriteHeader(code int) {
	lrw.statusCode = code
	lrw.ResponseWriter.WriteHeader(code)
}

func (lrw *loggingResponseWriter) Flush() {
	if flusher, ok := lrw.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (lrw *loggingResponseWriter) Unwrap() http.ResponseWriter {
	return lrw.ResponseWriter
}

func RecoveryMiddleware(next http.Handler) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				log.Printf("PANIC recovered: %v [%s %s]", err, r.Method, r.URL.Path)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func RequestLoggerMiddleware(next http.Handler) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lrw := NewLoggingResponseWriter(w)
		next.ServeHTTP(lrw, r)
		log.Printf("Method %s Path: %s, %d ", r.Method, r.URL.Path, lrw.statusCode)
	})
}

// ProjectStorageMiddleware serializes project access with storage conversion
// and prevents a project from exposing a partial representation.
func ProjectStorageMiddleware(next http.Handler) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) > 0 && parts[0] != "" {
			projectPath, err := safeProjectPath(CONFIG.ProjectsDir, parts[0])
			if err == nil && utils.FileExists(projectPath) {
				isConversionRoute := len(parts) == 2 && parts[1] == "storage-conversion"
				isSyncEventsRoute := len(parts) == 2 && parts[1] == "sync-events"
				if !isConversionRoute && !isSyncEventsRoute {
					if chunk_service.ProjectConversionActive(projectPath) {
						http.Error(w, "Project is unavailable while its storage is being converted", http.StatusServiceUnavailable)
						return
					}
					unlock := chunk_service.LockProjectRequest(projectPath)
					defer unlock()
				}
				if !isConversionRoute && !isSyncEventsRoute && !chunk_service.StorageDirectoryAvailable() {
					db, openErr := utils.OpenDb(projectPath)
					if openErr == nil {
						tx, beginErr := db.Beginx()
						if beginErr == nil {
							mode, modeErr := chunk_service.GetProjectStorageMode(tx)
							tx.Rollback()
							db.Close()
							if modeErr == nil && mode == chunk_service.StorageModeDeflated {
								http.Error(w, "Project storage is unavailable", http.StatusServiceUnavailable)
								return
							}
						} else {
							db.Close()
						}
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// func ClientValidationMiddleware(next http.Handler) http.HandlerFunc {
// 	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
// 		lrw := NewLoggingResponseWriter(w)
// 		next.ServeHTTP(lrw, r)
// 		log.Printf("Method %s Path: %s, %d ", r.Method, r.URL.Path, lrw.statusCode)
// 	})
// }

func (s *APIServer) Run() error {
	router := &projectMux{http.NewServeMux()}

	// Rate limiter for auth endpoints
	authLimiter := newIPRateLimiter(5, time.Minute)
	storageConversionLimiter := newIPRateLimiter(5, time.Minute)

	// Studio integration /test issues outbound HTTP per call; cap it.
	integrationTestLimiter := newIPRateLimiter(10, time.Minute)
	inviteLookupLimiter := newIPRateLimiter(15, time.Minute)

	// ============================================
	// Authentication Endpoints
	// ============================================
	router.HandleFunc("POST /auth/register", rateLimitHandler(authLimiter, RegisterUserHandler))
	router.HandleFunc("POST /auth/login", rateLimitHandler(authLimiter, LoginUserHandler))
	router.HandleFunc("GET /auth/logout", LogoutUserHandler)
	router.HandleFunc("GET /auth/authenticated", UserAuthenticatedHandler)
	router.HandleFunc("GET /auth/email-exists/{email}", CheckEmailExistHandler)
	router.HandleFunc("GET /auth/username-exists/{username}", CheckUsernameExistHandler)
	router.HandleFunc("GET /auth/user", GetCurrentUserHandler)
	router.HandleFunc("GET /auth/sso/{provider}", rateLimitHandler(authLimiter, StartOIDCLoginHandler))
	router.HandleFunc("GET /auth/sso/{provider}/callback", rateLimitHandler(authLimiter, OIDCCallbackHandler))
	router.HandleFunc("GET /auth/invite/{token}", rateLimitHandler(inviteLookupLimiter, GetInviteHandler))
	router.HandleFunc("POST /auth/invite/accept", rateLimitHandler(authLimiter, AcceptInviteHandler))
	router.HandleFunc("POST /auth/forgot-password", rateLimitHandler(authLimiter, ForgotPasswordHandler))
	router.HandleFunc("POST /auth/reset-password", rateLimitHandler(authLimiter, ResetPasswordHandler))
	router.HandleFunc("GET /invite", InviteBounceHandler)
	router.HandleFunc("GET /reset-password", ResetPasswordBounceHandler)

	// ============================================
	// User Profile Endpoints (basic fields only)
	// ============================================
	router.HandleFunc("PUT /auth/user/profile", UpdateCurrentUserHandler)
	router.HandleFunc("POST /auth/user/photo", UpdateCurrentUserPhotoHandler)
	router.HandleFunc("POST /auth/change-password", rateLimitHandler(authLimiter, ChangeUserPasswordHandler))

	// ============================================
	// System Endpoints
	// ============================================
	router.HandleFunc("GET /ping", PingHandler)
	router.HandleFunc("GET /version", VersionHandler)
	router.HandleFunc("GET /usage", GetUsageHandler)
	router.HandleFunc("GET /studio-key", GetStudioKeyHandler)
	router.HandleFunc("GET /studio-info", GetStudioInfoHandler)
	router.HandleFunc("PUT /studio-info", UpdateStudioInfoHandler)
	router.HandleFunc("GET /studio/logo", GetStudioLogoHandler)
	router.HandleFunc("POST /studio/logo", UploadStudioLogoHandler)
	router.HandleFunc("DELETE /studio/logo", DeleteStudioLogoHandler)
	router.HandleFunc("GET /storage-conversions", GetStorageConversionsHandler)
	router.HandleFunc("GET /api/me/activity", GetStudioActivityHandler)
	router.HandleFunc("GET /api/me/contributions", GetStudioContributionsHandler)
	router.HandleFunc("GET /api/me/notifications", GetStudioNotificationsHandler)
	router.HandleFunc("POST /api/me/notifications/{id}/read", MarkStudioNotificationReadHandler)
	router.HandleFunc("POST /api/me/notifications/read-all", MarkAllStudioNotificationsReadHandler)
	router.HandleFunc("GET /api/me/notification-channels", GetStudioNotificationChannelsHandler)
	router.HandleFunc("PUT /api/me/notification-channels/{channel}", SaveStudioNotificationChannelHandler)
	router.HandleFunc("POST /api/me/notification-channels/{channel}/verify", RequestStudioChannelVerificationHandler)
	router.HandleFunc("POST /api/me/notification-channels/{channel}/confirm", ConfirmStudioChannelVerificationHandler)
	router.HandleFunc("GET /api/me/subscriptions/{project_id}/{asset_id}", GetStudioAssetSubscriptionHandler)
	router.HandleFunc("PUT /api/me/subscriptions/{project_id}/{asset_id}", SaveStudioAssetSubscriptionHandler)
	router.HandleFunc("DELETE /api/me/subscriptions/{project_id}/{asset_id}", DeleteStudioAssetSubscriptionHandler)
	router.HandleFunc("POST /admin/dashboard/backfill-contributions", AdminBackfillStudioContributionsHandler)
	studioExtension.RegisterRoutes(router.ServeMux)

	// ============================================
	// Studio User Management Endpoints
	// ============================================
	router.HandleFunc("GET /studio/persons", GetStudioUsersHandler)
	router.HandleFunc("POST /studio/person", AddStudioUserHandler)
	router.HandleFunc("PUT /studio/person/role", ChangeStudioUserRoleHandler)
	router.HandleFunc("DELETE /studio/person/{user_id}", RemoveStudioUserHandler)
	router.HandleFunc("POST /studio/person/{user_id}/password-reset", AdminPasswordResetHandler)
	router.HandleFunc("GET /studio/invitations", ListStudioInvitationsHandler)
	router.HandleFunc("POST /studio/invitations/{id}/resend", ResendStudioInvitationHandler)
	router.HandleFunc("DELETE /studio/invitations/{id}", RevokeStudioInvitationHandler)
	router.HandleFunc("GET /studio/mail", GetStudioMailHandler)
	router.HandleFunc("PUT /studio/mail", SaveStudioMailHandler)
	router.HandleFunc("POST /studio/mail/test", rateLimitHandler(integrationTestLimiter, TestStudioMailHandler))
	router.HandleFunc("GET /studio/auth", GetStudioAuthHandler)
	router.HandleFunc("PUT /studio/auth/policy", SaveStudioAuthPolicyHandler)
	router.HandleFunc("POST /studio/auth/providers", CreateAuthProviderHandler)
	router.HandleFunc("PUT /studio/auth/providers/{provider_id}", UpdateAuthProviderHandler)
	router.HandleFunc("DELETE /studio/auth/providers/{provider_id}", DeleteAuthProviderHandler)
	router.HandleFunc("POST /studio/auth/providers/{provider_id}/test", TestAuthProviderHandler)

	// ============================================
	// User Lookup Endpoints
	// ============================================
	router.HandleFunc("GET /auth/persons/{user_id}", GetUserByIdHandler)
	router.HandleFunc("GET /auth/person/{email_or_username}", GetUserHandler)
	router.HandleFunc("GET /auth/person/{user_id}/photo", GetUserPhotoHandler)

	// ============================================
	// Project Endpoints
	// ============================================
	router.HandleFunc("POST /{project}", PostProjectHandler)
	router.HandleFunc("PUT /{project}", RenameProjectHandler)
	router.HandleFunc("DELETE /{project}", DeleteProjectHandler)
	router.HandleFunc("GET /{project}", GetProjectHandler)
	router.HandleFunc("GET /{project}/sync-token", GetProjectSyncTokenHandler)
	router.HandleFunc("GET /{project}/sync-events", GetSyncEventsHandler)
	router.HandleFunc("PUT /{project}/icon", SetProjectIconHandler)
	router.HandleFunc("PUT /{project}/ignore-list", SetProjectIgnoreListHandler)
	router.HandleFunc("PUT /{project}/toggle-close", ToggleProjectCloseHandler)
	router.HandleFunc("GET /{project}/sync/changes", GetReplicaChanges)
	router.HandleFunc("GET /{project}/activity", GetProjectActivity)
	router.HandleFunc("POST /{project}/sync/publish", PostReplicaPublish)
	router.HandleFunc("GET /{project}/data", GetDataHandler)
	router.HandleFunc("POST /{project}/data", PostDataHandler)
	router.HandleFunc("GET /{project}/chunks", GetChunksHandler)
	router.HandleFunc("GET /{project}/stream-chunks", StreamChunksHandler)
	router.HandleFunc("POST /{project}/chunks", PostChunksHandler)
	router.HandleFunc("GET /{project}/chunks-missing", ChunksMissingHandler)
	router.HandleFunc("GET /{project}/chunks-info", GetChunksInfoHandler)
	router.HandleFunc("GET /{project}/previews", GetPreviewsHandler)
	router.HandleFunc("GET /{project}/preview", GetProjectPreview)
	router.HandleFunc("POST /{project}/previews", PostPreviewsHandler)
	router.HandleFunc("GET /{project}/previews-exist", PreviewsExistHandler)
	router.HandleFunc("GET /{project}/storage-conversion", GetStorageConversionHandler)
	router.HandleFunc("POST /{project}/storage-conversion", rateLimitHandler(storageConversionLimiter, StartStorageConversionHandler))
	router.HandleFunc("GET /projects", GetProjectsHandler)

	// ============================================
	// Project Status
	// ============================================
	router.HandleFunc("PUT /{project}/status", UpdateStatusHandler)
	router.HandleFunc("PATCH /{project}/assets", PatchAssetsHandler)
	router.HandleFunc("PATCH /{project}/collections", PatchCollectionsHandler)
	router.HandleFunc("PUT /{project}/asset-types/{type_id}", PutAssetTypeHandler)
	router.HandleFunc("PUT /{project}/collection-types/{type_id}", PutCollectionTypeHandler)

	// ============================================
	// Project Collaborator Endpoints
	// ============================================
	router.HandleFunc("POST /{project}/collaborators", AddProjectCollaboratorHandler)
	router.HandleFunc("DELETE /{project}/collaborators/{user_id}", RemoveProjectCollaboratorHandler)
	router.HandleFunc("GET /{project}/collaborators", GetProjectCollaboratorsHandler)

	// ============================================
	// Studio Integrations (Kitsu, etc.)
	// 4-segment shape under /studio/ avoids any collision with /{project}/... routes;
	// {studio_id} is accepted but ignored (single-tenant).
	// ============================================
	router.HandleFunc("GET /studio/integrations/{studio_id}/{integration_id}", GetStudioIntegrationHandler)
	router.HandleFunc("PUT /studio/integrations/{studio_id}/{integration_id}", SaveStudioIntegrationHandler)
	router.HandleFunc("DELETE /studio/integrations/{studio_id}/{integration_id}", DeleteStudioIntegrationHandler)
	router.HandleFunc("POST /studio/integrations/{studio_id}/{integration_id}/test", rateLimitHandler(integrationTestLimiter, TestStudioIntegrationHandler))
	router.HandleFunc("PATCH /studio/integrations/{studio_id}/{integration_id}/enabled", SetStudioIntegrationEnabledHandler)

	c := cors.New(cors.Options{
		AllowedOrigins: []string{
			"https://*.clustta.com",
			"http://localhost:1420",
			"http://wails.localhost:*",
		},
		AllowedMethods:   []string{"GET", "POST", "PUT", "PATCH", "DELETE"},
		ExposedHeaders:   []string{compatibility.APIVersionHeader},
		AllowedHeaders:   []string{compatibility.APIVersionHeader, "Content-Type", "Authorization", "Clustta-Agent", "Cookie"},
		AllowCredentials: true,
	})

	// Wrap with session manager for auth endpoints
	handlerWithStorage := ProjectStorageMiddleware(c.Handler(router))
	handlerWithAuthentication := ApiTokenMiddleware(handlerWithStorage)
	handlerWithSession := sessionManager.LoadAndSave(handlerWithAuthentication)
	handlerWithRecovery := RecoveryMiddleware(handlerWithSession)
	handlerWithLogging := RequestLoggerMiddleware(handlerWithRecovery)

	server := http.Server{
		Addr:         s.addr,
		Handler:      handlerWithLogging,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	log.Printf("Server has started %s", s.addr)

	return server.ListenAndServe()
}
