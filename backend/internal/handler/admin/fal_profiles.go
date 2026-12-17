package admin

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/pkg/falmodel"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// The account supplies the authenticated catalog connection. A contract is
// shared by endpoint, but importing one never changes an account's mapping.
func (h *AccountHandler) FalProfile(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	endpoint := c.Query("endpoint_id")
	if err != nil || id <= 0 || endpoint == "" {
		response.BadRequest(c, "Account ID and endpoint_id are required")
		return
	}
	ctx := c.Request.Context()
	account, err := h.adminService.GetAccount(ctx, id)
	if err != nil || account == nil {
		response.NotFound(c, "Account not found")
		return
	}
	if h.accountTestService == nil {
		response.InternalError(c, "Account test service is not configured")
		return
	}
	var result any
	switch c.Request.Method {
	case http.MethodGet:
		result, err = h.accountTestService.PreviewFalProfile(ctx, account, endpoint)
	case http.MethodPut:
		var request struct {
			Version string           `json:"version" binding:"required"`
			Options falmodel.Options `json:"options"`
		}
		if c.ShouldBindJSON(&request) != nil {
			response.BadRequest(c, "Invalid fal profile options")
			return
		}
		err = h.accountTestService.SaveFalProfile(ctx, account, endpoint, request.Version, request.Options)
	case http.MethodDelete:
		err = h.accountTestService.DeleteFalProfile(ctx, account, endpoint)
	}
	if err != nil {
		var upstream *service.UpstreamModelSyncError
		if errors.As(err, &upstream) {
			response.Error(c, http.StatusBadGateway, upstream.SafeMessage())
			return
		}
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, result)
}
