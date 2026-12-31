package handler

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"time"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/videotask"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

func (h *VideoTaskHandler) FalImages(c *gin.Context) {
	if !h.SupportsProvider(service.PlatformFal) {
		writeVideoTaskServiceError(c, service.ErrVideoTaskTemporarilyUnavailable, "")
		return
	}
	key, subject, ok := videoTaskIdentity(c)
	if !ok {
		return
	}
	body, err := pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
	if err != nil {
		if !middleware.RejectRequestBodyReadError(c, "handler.fal_images", err) {
			middleware.AbortWithRequestBodyReadFailure(c, "handler.fal_images", err)
		}
		return
	}
	req, format, err := service.ParseFalImagesRequest(c, body)
	if err != nil {
		if middleware.RejectRequestBodyMemoryOverload(c, err) {
			return
		}
		videoTaskError(c, http.StatusBadRequest, "invalid_request_error", "", err.Error(), "")
		return
	}
	h.create(c, key, subject, service.PlatformFal, req, format)
}

// The durable worker owns upstream polling, capture and refunds. A disconnected
// Images client only stops waiting. Its request ID remains readable via /media.
func (h *VideoTaskHandler) writeFalImage(c *gin.Context, task videotask.Task, format string) {
	key, subject, ok := videoTaskIdentity(c)
	if !ok {
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("X-Media-Request-Id", task.ID)
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Minute)
	defer cancel()
	for {
		switch task.State {
		case "succeeded":
			if task.MediaType != "image" || task.Provider != service.PlatformFal || !service.ValidFalImageResultURL(task.ResultURL) {
				writeVideoTaskServiceError(c, service.ErrVideoTaskUpstream, task.ID)
				return
			}
			item := gin.H{"url": task.ResultURL}
			if format == "b64_json" {
				encoded, err := h.falImageBase64(ctx, task)
				if err != nil {
					videoTaskError(c, http.StatusBadGateway, "upstream_error", "media_download_failed", "Image generated but download failed. Retrieve it using the request ID.", task.ID)
					return
				}
				item = gin.H{"b64_json": encoded}
			}
			c.JSON(http.StatusOK, gin.H{"created": task.CreatedAt.Unix(), "data": []gin.H{item}})
			return
		case "failed":
			videoTaskError(c, http.StatusBadGateway, "upstream_error", firstNonEmptyString(task.ErrorCode, "generation_failed"), "Image generation failed", task.ID)
			return
		case "unknown":
			writeVideoTaskServiceError(c, service.ErrVideoTaskSubmissionUnknown, task.ID)
			return
		}
		select {
		case <-ctx.Done():
			videoTaskError(c, http.StatusGatewayTimeout, "timeout_error", "media_pending", "Image generation may still be running. Check the request ID before retrying.", task.ID)
			return
		case <-time.After(time.Second):
		}
		next, err := h.tasks.Get(ctx, task.ID, subject.UserID, key.ID, *key.GroupID)
		if err != nil {
			videoTaskError(c, http.StatusServiceUnavailable, "api_error", "media_status_unavailable", "Unable to read the generation status. Check the request ID before retrying.", task.ID)
			return
		}
		task = next
	}
}

func (h *VideoTaskHandler) falImageBase64(ctx context.Context, task videotask.Task) (string, error) {
	// Reuse the provider's host checks and proxy, never follow a URL supplied
	// by the caller. Bound buffering separately from streaming media downloads.
	resp, err := h.tasks.OpenContent(ctx, task, "")
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	const limit = 32 << 20
	if err != nil || resp == nil || resp.Body == nil || resp.StatusCode != http.StatusOK || resp.ContentLength > limit {
		return "", service.ErrVideoTaskUpstream
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) == 0 || len(data) > limit {
		return "", service.ErrVideoTaskUpstream
	}
	switch http.DetectContentType(data) {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return base64.StdEncoding.EncodeToString(data), nil
	}
	return "", service.ErrVideoTaskUpstream
}
