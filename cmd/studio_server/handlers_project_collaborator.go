package main

import (
	"clustta/internal/error_service"
	"clustta/internal/repository"
	"clustta/internal/utils"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// AddProjectCollaboratorHandler adds collaborators to a project.
// Requires the requesting user to have the add_user permission in the project.
func AddProjectCollaboratorHandler(w http.ResponseWriter, r *http.Request) {
	projectName := r.PathValue("project")
	projectFolder := CONFIG.ProjectsDir
	projectPath := filepath.Join(projectFolder, projectName+".clst")

	if !utils.FileExists(projectPath) {
		SendErrorResponse(w, "Project not found", http.StatusNotFound)
		return
	}

	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}
	callerStudioUser, callerInStudio, studioErr := getStudioUser(authUser.Id)
	if studioErr != nil {
		SendErrorResponse(w, "Error checking studio membership", http.StatusInternalServerError)
		return
	}
	if !callerInStudio {
		SendErrorResponse(w, "You are not a member of this studio", http.StatusForbidden)
		return
	}
	if strings.EqualFold(callerStudioUser.RoleName, "guest") {
		SendErrorResponse(w, "Guests cannot manage project collaborators", http.StatusForbidden)
		return
	}

	// Open project DB and check permission
	dbConn, err := utils.OpenDb(projectPath)
	if err != nil {
		SendErrorResponse(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	defer dbConn.Close()

	ptx, err := dbConn.Beginx()
	if err != nil {
		SendErrorResponse(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	defer ptx.Rollback()

	requestingUser, err := repository.GetUser(ptx, authUser.Id)
	if err != nil {
		SendErrorResponse(w, "You are not a member of this project", http.StatusForbidden)
		return
	}
	if !requestingUser.Role.AddUser {
		SendErrorResponse(w, "You do not have permission to add users", http.StatusForbidden)
		return
	}

	var body struct {
		UserIds []string `json:"user_ids"`
		Role    string   `json:"role"`
	}
	err = json.NewDecoder(r.Body).Decode(&body)
	if err != nil || len(body.UserIds) == 0 {
		SendErrorResponse(w, "user_ids is required", http.StatusBadRequest)
		return
	}
	if body.Role == "" {
		body.Role = "artist"
	}

	targetRole, err := repository.GetRoleByNameCaseInsensitive(ptx, body.Role)
	if err != nil {
		SendErrorResponse(w, "Role not found", http.StatusBadRequest)
		return
	}
	isAssigningAdmin := strings.EqualFold(targetRole.Name, "admin")
	callerIsAdmin := strings.EqualFold(requestingUser.Role.Name, "admin") || strings.EqualFold(callerStudioUser.RoleName, studioAdminRole)
	if isAssigningAdmin && !callerIsAdmin {
		SendErrorResponse(w, "Only project or studio admins can assign the admin role", http.StatusForbidden)
		return
	}

	type addResult struct {
		UserId  string `json:"user_id"`
		Status  string `json:"status"`
		Message string `json:"message,omitempty"`
	}

	results := []addResult{}
	addedUserIds := []string{}
	now := time.Now().Unix()

	for _, userId := range body.UserIds {
		if userId == authUser.Id {
			results = append(results, addResult{UserId: userId, Status: "skipped", Message: "Cannot add yourself"})
			continue
		}

		// Verify user is a studio member
		serverUser, exists, lookupErr := getStudioUser(userId)
		if lookupErr != nil {
			results = append(results, addResult{UserId: userId, Status: "error", Message: "Failed to check studio membership"})
			continue
		}
		if !exists {
			results = append(results, addResult{UserId: userId, Status: "error", Message: "User is not a studio member"})
			continue
		}
		if isAssigningAdmin && strings.EqualFold(serverUser.RoleName, "guest") {
			results = append(results, addResult{UserId: userId, Status: "error", Message: "Studio guests cannot be assigned the project admin role"})
			continue
		}

		// Check if already in the project
		existingUser, _ := repository.GetUser(ptx, userId)
		if existingUser.Id != "" {
			results = append(results, addResult{UserId: userId, Status: "skipped", Message: "Already in project"})
			continue
		}

		// Add user to the project .clst file
		_, err = repository.AddKnownUser(ptx, serverUser.Id, serverUser.Email, serverUser.UserName, serverUser.FirstName, serverUser.LastName, targetRole.Id, nil, false)
		if err != nil {
			SendErrorResponse(w, "Failed to add project member", http.StatusInternalServerError)
			return
		}

		addedUserIds = append(addedUserIds, userId)
		results = append(results, addResult{UserId: userId, Status: "added"})
	}

	if len(addedUserIds) > 0 {
		if err := utils.SetProjectSyncToken(ptx, utils.GenerateToken()); err != nil {
			SendErrorResponse(w, "Failed to update project revision", http.StatusInternalServerError)
			return
		}
	}
	if err := ptx.Commit(); err != nil {
		SendErrorResponse(w, "Failed to commit project membership", http.StatusInternalServerError)
		return
	}
	if len(addedUserIds) > 0 {
		notifyProjectSyncEvent(projectPath)
	}

	// Add to studio_project_user for fast lookup (after .clst commit to avoid DB lock)
	if len(addedUserIds) > 0 {
		sudb, err := openStudioProjectRegistryDB()
		if err != nil {
			log.Printf("[AddProjectCollaborator] Failed to open studio_users DB: %v", err)
		} else {
			actorName := formatStudioActorName(authUser.FirstName, authUser.LastName, authUser.Username)
			studioName := studioDisplayLabel()
			for _, userId := range addedUserIds {
				_, execErr := sudb.Exec("INSERT OR IGNORE INTO studio_project_user (project_name, user_id, added_at) VALUES (?, ?, ?)",
					projectName, userId, now)
				if execErr != nil {
					log.Printf("[AddProjectCollaborator] Failed to insert into studio_project_user (project=%s, user=%s): %v", projectName, userId, execErr)
				}
				var addedUser struct {
					FirstName string `db:"first_name"`
					LastName  string `db:"last_name"`
					Username  string `db:"username"`
				}
				memberName := "a collaborator"
				if lookupErr := sudb.Get(&addedUser, `SELECT first_name, last_name, username FROM "user" WHERE id = $1`, userId); lookupErr == nil {
					if formatted := formatStudioActorName(addedUser.FirstName, addedUser.LastName, addedUser.Username); formatted != "" {
						memberName = formatted
					}
				}
				notifBody := fmt.Sprintf("%s added you to this project.", actorName)
				if strings.TrimSpace(body.Role) != "" {
					notifBody = fmt.Sprintf("%s added you as %s.", actorName, body.Role)
				}
				_ = recordStudioDashboardActivity(sudb, studioActivityItem{
					Type:        "collaborator.added",
					StudioID:    CONFIG.InstallationID,
					StudioName:  studioName,
					ProjectID:   projectName,
					ProjectName: projectName,
					ActorID:     authUser.Id,
					ActorName:   actorName,
					Summary:     fmt.Sprintf("added %s to %s", memberName, projectName),
				})
				_ = createStudioDashboardNotification(sudb, userId, studioNotificationItem{
					Kind:  "project_collaborator",
					Title: fmt.Sprintf("Added to %s", projectName),
					Body:  notifBody,
				})
			}
			sudb.Close()
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(results)
}

// RemoveProjectCollaboratorHandler removes a collaborator from a project.
func RemoveProjectCollaboratorHandler(w http.ResponseWriter, r *http.Request) {
	projectName := r.PathValue("project")
	collabUserId := r.PathValue("user_id")
	projectFolder := CONFIG.ProjectsDir
	projectPath := filepath.Join(projectFolder, projectName+".clst")

	if !utils.FileExists(projectPath) {
		SendErrorResponse(w, "Project not found", http.StatusNotFound)
		return
	}

	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}
	callerStudioUser, callerInStudio, studioErr := getStudioUser(authUser.Id)
	if studioErr != nil {
		SendErrorResponse(w, "Error checking studio membership", http.StatusInternalServerError)
		return
	}
	if !callerInStudio {
		SendErrorResponse(w, "You are not a member of this studio", http.StatusForbidden)
		return
	}
	if strings.EqualFold(callerStudioUser.RoleName, "guest") {
		SendErrorResponse(w, "Guests cannot manage project collaborators", http.StatusForbidden)
		return
	}

	dbConn, err := utils.OpenDb(projectPath)
	if err != nil {
		SendErrorResponse(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	defer dbConn.Close()

	ptx, err := dbConn.Beginx()
	if err != nil {
		SendErrorResponse(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	defer ptx.Rollback()

	requestingUser, err := repository.GetUser(ptx, authUser.Id)
	if err != nil {
		SendErrorResponse(w, "You are not a member of this project", http.StatusForbidden)
		return
	}
	if !requestingUser.Role.RemoveUser {
		SendErrorResponse(w, "You do not have permission to remove users", http.StatusForbidden)
		return
	}

	err = repository.RemoveProjectCollaborator(ptx, authUser.Id, collabUserId, strings.EqualFold(callerStudioUser.RoleName, studioAdminRole))
	if err != nil {
		switch {
		case errors.Is(err, error_service.ErrCannotRemoveSelf):
			SendErrorResponse(w, "Cannot remove yourself from the project", http.StatusBadRequest)
		case errors.Is(err, error_service.ErrUserNotFound):
			SendErrorResponse(w, "Collaborator not found in project", http.StatusNotFound)
		case errors.Is(err, error_service.ErrAdminRoleRequired):
			SendErrorResponse(w, "Only project or studio admins can remove an admin", http.StatusForbidden)
		case errors.Is(err, error_service.ErrMustHaveAdmin):
			SendErrorResponse(w, "Cannot remove the last project admin", http.StatusConflict)
		case errors.Is(err, error_service.ErrUserHaveAssetAssigned):
			SendErrorResponse(w, "Collaborator has assigned assets", http.StatusConflict)
		default:
			SendErrorResponse(w, "Error removing user from project", http.StatusInternalServerError)
		}
		return
	}

	if err := utils.SetProjectSyncToken(ptx, utils.GenerateToken()); err != nil {
		SendErrorResponse(w, "Failed to update project revision", http.StatusInternalServerError)
		return
	}
	if err := ptx.Commit(); err != nil {
		SendErrorResponse(w, "Failed to commit project membership", http.StatusInternalServerError)
		return
	}
	notifyProjectSyncEvent(projectPath)

	// Remove from studio_project_user
	sudb, err := openStudioProjectRegistryDB()
	if err != nil {
		log.Printf("[RemoveProjectCollaborator] Failed to open studio_users DB: %v", err)
	} else {
		_, execErr := sudb.Exec("DELETE FROM studio_project_user WHERE project_name = ? AND user_id = ?", projectName, collabUserId)
		if execErr != nil {
			log.Printf("[RemoveProjectCollaborator] Failed to delete from studio_project_user: %v", execErr)
		}
		sudb.Close()
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{"message": "Collaborator removed"})
}

// GetProjectCollaboratorsHandler lists collaborators for a project.
func GetProjectCollaboratorsHandler(w http.ResponseWriter, r *http.Request) {
	projectName := r.PathValue("project")
	projectFolder := CONFIG.ProjectsDir
	projectPath := filepath.Join(projectFolder, projectName+".clst")

	if !utils.FileExists(projectPath) {
		SendErrorResponse(w, "Project not found", http.StatusNotFound)
		return
	}

	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}
	_, callerInStudio, studioErr := getStudioUser(authUser.Id)
	if studioErr != nil {
		SendErrorResponse(w, "Error checking studio membership", http.StatusInternalServerError)
		return
	}
	if !callerInStudio {
		SendErrorResponse(w, "You are not a member of this studio", http.StatusForbidden)
		return
	}

	dbConn, err := utils.OpenDb(projectPath)
	if err != nil {
		SendErrorResponse(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	defer dbConn.Close()

	ptx, err := dbConn.Beginx()
	if err != nil {
		SendErrorResponse(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	defer ptx.Rollback()

	// Verify the requesting user is in the project
	_, err = repository.GetUser(ptx, authUser.Id)
	if err != nil {
		SendErrorResponse(w, "You are not a member of this project", http.StatusForbidden)
		return
	}

	users, err := repository.GetUsers(ptx)
	if err != nil {
		SendErrorResponse(w, "Error fetching collaborators", http.StatusInternalServerError)
		return
	}

	type collaboratorInfo struct {
		Id        string `json:"id"`
		UserId    string `json:"user_id"`
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
		Username  string `json:"username"`
		Email     string `json:"email"`
		RoleName  string `json:"role_name"`
		RoleId    string `json:"role_id"`
	}

	collaborators := []collaboratorInfo{}
	for _, user := range users {
		collaborators = append(collaborators, collaboratorInfo{
			Id:        user.Id,
			UserId:    user.Id,
			FirstName: user.FirstName,
			LastName:  user.LastName,
			Username:  user.Username,
			Email:     user.Email,
			RoleName:  user.Role.Name,
			RoleId:    user.RoleId,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(collaborators)
}
