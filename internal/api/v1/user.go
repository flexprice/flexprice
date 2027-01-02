package v1

import (
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

func NewUserHandler(userService service.UserService, logger *logger.Logger) *UserHandler {
	return &UserHandler{userService: userService, logger: logger}
}

type UserHandler struct {
	userService service.UserService
	logger      *logger.Logger
}

// @Summary Get current user
// @ID getUserInfo
// @Description Use to show the logged-in user's profile in the UI or to check permissions and roles for the current session.
// @Tags Users
// @Produce json
// @Security ApiKeyAuth
// @Success 200 {object} dto.UserResponse
// @Failure 401 {object} ierr.ErrorResponse "Unauthorized"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /users/me [get]
func (h *UserHandler) GetUserInfo(c *gin.Context) {
	user, err := h.userService.GetUserInfo(c.Request.Context())
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, user)
}

// @Summary Create user or service account
// @ID createUser
// @Description Create a user account (type=user, email required; returns user + password for login) or a service account (type=service_account, roles required) for API/automation access.
// @Tags Users
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param request body dto.CreateUserRequest true "Create user (email, type=user) or service account (type=service_account, roles)"
// @Success 201 {object} dto.CreateUserResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /users [post]
func (h *UserHandler) CreateUser(c *gin.Context) {
	var req dto.CreateUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Error(c.Request.Context(), "invalid request body", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid request. For user: type and email required. For service_account: type and roles required.").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.userService.CreateUser(c.Request.Context(), &req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to create user", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusCreated, resp)
}

// @Summary Update current user
// @ID updateUser
// @Description Update the current authenticated user. Supports name and metadata updates.
// @Tags Users
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param request body dto.UpdateUserRequest true "Update user request"
// @Success 200 {object} dto.UpdateUserResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /users/me [put]
func (h *UserHandler) UpdateUser(c *gin.Context) {
	var req dto.UpdateUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Error(c.Request.Context(), "invalid request body", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid request body").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.userService.UpdateUser(c.Request.Context(), &req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to update user", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Query users
// @ID queryUser
// @Description Use when listing or searching service accounts in an admin UI, or when auditing who has API access and which roles they have.
// @Tags Users
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param filter body types.UserFilter true "Filter"
// @Success 200 {object} dto.ListUsersResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /users/search [post]
func (h *UserHandler) QueryUsers(c *gin.Context) {
	var filter types.UserFilter
	if err := c.ShouldBindJSON(&filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}

	// Set default limit if not provided
	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	// If no type is specified, default to service_account for backward compatibility
	// But allow users to explicitly filter by type="user" or type="service_account"
	if filter.Type == nil {
		filter.Type = lo.ToPtr(types.UserTypeServiceAccount)
	}

	users, err := h.userService.ListUsersByFilter(c.Request.Context(), &filter)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to list service accounts", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, users)
}

// @Summary Update service account
// @ID updateServiceAccount
// @Description Update a service account by ID (name only).
// @Tags Users
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Service Account ID"
// @Param request body dto.UpdateServiceAccountRequest true "Update service account request"
// @Success 200 {object} dto.UpdateServiceAccountResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /users/{id} [put]
func (h *UserHandler) UpdateServiceAccount(c *gin.Context) {
	id := c.Param("id")
	var req dto.UpdateServiceAccountRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Error(c.Request.Context(), "invalid request body", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid request body").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.userService.UpdateServiceAccount(c.Request.Context(), id, &req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to update service account", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Update user roles
// @ID updateUserRoles
// @Description Update the roles of a user account (not service accounts — their roles are fixed at creation). Restricted to super_admin; a caller cannot update their own roles. Blocked with a 400 if the user has any active (published, unexpired) API key in any environment, since a key's permissions are snapshotted at creation time and would otherwise silently keep running on the old roles; the error lists the active keys grouped by environment ID so the caller can prompt to expire them first, then retry.
// @Tags Users
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "User ID"
// @Param request body dto.UpdateUserRolesRequest true "Update user roles request"
// @Success 200 {object} dto.UpdateUserRolesResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request, or user has active API keys that must be expired first"
// @Failure 403 {object} ierr.ErrorResponse "Forbidden"
// @Failure 404 {object} ierr.ErrorResponse "Not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /users/{id}/roles [put]
func (h *UserHandler) UpdateUserRoles(c *gin.Context) {
	id := c.Param("id")
	var req dto.UpdateUserRolesRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Error(c.Request.Context(), "invalid request body", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid request body").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.userService.UpdateUserRoles(c.Request.Context(), id, &req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to update user roles", "error", err, "user_id", id)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Delete service account
// @ID deleteServiceAccount
// @Description Soft-delete (archive) a service account by ID.
// @Tags Users
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Service Account ID"
// @Success 204 "No content"
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /users/{id} [delete]
func (h *UserHandler) DeleteUser(c *gin.Context) {
	id := c.Param("id")
	if err := h.userService.DeleteUser(c.Request.Context(), id); err != nil {
		h.logger.Error(c.Request.Context(), "failed to delete user", "error", err)
		c.Error(err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *UserHandler) CreateSupportChatToken(c *gin.Context) {
	resp, err := h.userService.CreateSupportChatToken(c.Request.Context())
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// ChangePassword sets a new password for the signed-in user.
// Used by the dashboard only, so it is left out of the public API spec.
func (h *UserHandler) ChangePassword(c *gin.Context) {
	var req dto.ChangePasswordRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Please check the request payload").
			Mark(ierr.ErrValidation))
		return
	}

	if err := h.userService.ChangePassword(c.Request.Context(), &req); err != nil {
		c.Error(err)
		return
	}

	c.Status(http.StatusNoContent)
}

// CreatePasswordLink returns a one-time link for a team member to set their password.
// Used by the dashboard only, so it is left out of the public API spec.
func (h *UserHandler) CreatePasswordLink(c *gin.Context) {
	link, err := h.userService.CreatePasswordLink(c.Request.Context(), c.Param("id"))
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to create password link", "error", err)
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, link)
}

// @Summary Remove user from tenant
// @ID removeUser
// @Description Remove a human user (type=user) from the current tenant. Also revokes every API key the user owns, in all environments. Not supported for service accounts; use DELETE /users/{id} for those.
// @Tags Users
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "User ID"
// @Success 204 "No content"
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /users/{id}/remove [post]
func (h *UserHandler) RemoveUser(c *gin.Context) {
	id := c.Param("id")
	if err := h.userService.RemoveUser(c.Request.Context(), id); err != nil {
		h.logger.Error(c.Request.Context(), "failed to remove user", "error", err)
		c.Error(err)
		return
	}
	c.Status(http.StatusNoContent)
}
