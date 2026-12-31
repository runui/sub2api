package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/requestmodel"
	"github.com/Wei-Shaw/sub2api/internal/pkg/videotask"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/util/urlvalidator"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

type videoTasks interface {
	SupportsProvider(string) bool
	Replay(context.Context, service.VideoTaskRequest) (videotask.Task, bool, error)
	Submit(context.Context, string, service.VideoTaskRequest) (videotask.Task, error)
	Get(ctx context.Context, id string, userID, keyID, groupID int64) (videotask.Task, error)
	OpenContent(context.Context, videotask.Task, string) (*http.Response, error)
}

type VideoTaskHandler struct {
	tasks   videoTasks
	gateway *OpenAIGatewayHandler
}

func NewVideoTaskHandler(svc *service.VideoTaskService, gateway *OpenAIGatewayHandler) *VideoTaskHandler {
	h := &VideoTaskHandler{gateway: gateway}
	if svc != nil {
		h.tasks = svc
	}
	return h
}

func (h *VideoTaskHandler) SupportsProvider(provider string) bool {
	return h != nil && h.tasks != nil && h.tasks.SupportsProvider(provider)
}

// ReplayCreate is checked before resolving a new route or applying spending denial.
func (h *VideoTaskHandler) ReplayCreate(c *gin.Context, model string, body []byte) bool {
	if h == nil || h.tasks == nil || model == "" {
		return false
	}
	key, _ := middleware.GetAPIKeyFromContext(c)
	if key == nil || key.Group == nil || key.GroupID == nil || *key.GroupID <= 0 {
		return false
	}
	mediaType, _, _ := mime.ParseMediaType(c.GetHeader("Content-Type"))
	return h.tryReplay(c, key, model, mediaType, body)
}

func (h *VideoTaskHandler) Create(c *gin.Context, provider, model, routingModel string, body []byte) {
	if h == nil || h.tasks == nil {
		writeVideoTaskServiceError(c, service.ErrVideoTaskTemporarilyUnavailable, "")
		return
	}
	if key, subject, ok := videoTaskIdentity(c); ok {
		mediaType, _, _ := mime.ParseMediaType(c.GetHeader("Content-Type"))
		if strings.HasPrefix(mediaType, "multipart/") {
			videoTaskError(c, http.StatusBadRequest, "invalid_request_error", "", "Send a JSON media generation request", "")
			return
		}
		req, err := parseVideoTaskRequest(body)
		if err != nil {
			videoTaskError(c, http.StatusBadRequest, "invalid_request_error", "", err.Error(), "")
			return
		}
		// Output is bound by the route, never by a user-controlled JSON field.
		req.Model, req.RoutingModel, req.MediaType = model, routingModel, videotask.MediaOutput(c.FullPath())
		h.create(c, key, subject, provider, req, "")
	}
}

func (h *VideoTaskHandler) tryReplay(c *gin.Context, key *service.APIKey, model, mediaType string, body []byte) bool {
	values := c.Request.Header.Values("Idempotency-Key")
	if len(values) != 1 || strings.TrimSpace(values[0]) == "" || strings.HasPrefix(mediaType, "multipart/") ||
		key.Group.ID != *key.GroupID || key.Status == service.StatusAPIKeyExpired || key.IsExpired() {
		return false
	}
	req, err := parseVideoTaskRequest(body)
	if err != nil {
		return false
	}
	_, subject, ok := videoTaskIdentity(c)
	if !ok {
		return true
	}
	req.Model, req.UserID, req.APIKeyID, req.GroupID = model, subject.UserID, key.ID, *key.GroupID
	req.IdempotencyKey = strings.TrimSpace(values[0])
	req.MediaType = videotask.MediaOutput(c.FullPath())
	task, found, err := h.tasks.Replay(c.Request.Context(), req)
	if !found && err == nil {
		return false
	}
	setOpsRequestContext(c, model, false)
	setOpsEndpointContext(c, "", int16(service.RequestTypeSync))
	if err != nil {
		writeVideoTaskServiceError(c, err, task.ID)
	} else {
		writeVideoTaskAcknowledgment(c, task.ID)
	}
	return true
}

// Check before creating an async Images record as well as when executing it.
// A subscription never authorizes a fal balance reservation.
func allowMediaSubmission(c *gin.Context, key *service.APIKey, output string) bool {
	if key.Status == service.StatusAPIKeyExpired || key.IsExpired() {
		videoTaskError(c, http.StatusForbidden, "authentication_error", "API_KEY_EXPIRED", "API key has expired", "")
		return false
	}
	if key.GroupID == nil || key.Group == nil || key.Group.ID != *key.GroupID {
		writeVideoTaskServiceError(c, service.ErrVideoTaskNotFound, "")
		return false
	}
	if output == "image" && !service.GroupAllowsImageGeneration(key.Group) {
		videoTaskError(c, http.StatusForbidden, "permission_error", "image_generation_disabled", "Image generation is not enabled for this group", "")
		return false
	}
	if output == "" && !key.Group.AllowVideoGeneration {
		writeVideoTaskServiceError(c, service.ErrVideoGenerationDisabled, "")
		return false
	}
	subscription, _ := middleware.GetSubscriptionFromContext(c)
	if subscription != nil || key.Group.IsSubscriptionType() {
		videoTaskError(c, http.StatusBadRequest, "invalid_request_error", "", "Media generation requires a balance-billed group", "")
		return false
	}
	if values := c.Request.Header.Values("Idempotency-Key"); len(values) > 1 {
		videoTaskError(c, http.StatusBadRequest, "invalid_request_error", "", "Send only one Idempotency-Key header", "")
		return false
	}
	return true
}

// All fal entry points share admission, moderation, concurrency and one task
// submission. Only the Images protocol waits for the worker's settled result.
func (h *VideoTaskHandler) create(c *gin.Context, key *service.APIKey, subject middleware.AuthSubject, provider string, req service.VideoTaskRequest, imageFormat string) {
	model, output := req.Model, req.MediaType
	if !allowMediaSubmission(c, key, output) {
		return
	}
	req.APIKey, req.UserID, req.APIKeyID, req.GroupID = key, subject.UserID, key.ID, *key.GroupID
	req.IdempotencyKey = strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	setOpsRequestContext(c, model, false)
	setOpsEndpointContext(c, "", int16(service.RequestTypeSync))
	if imageFormat != "" {
		if req.IdempotencyKey != "" {
			task, found, err := h.tasks.Replay(c.Request.Context(), req)
			if err != nil {
				writeVideoTaskServiceError(c, err, task.ID)
				return
			}
			if found {
				h.writeFalImage(c, task, imageFormat)
				return
			}
		}
		if middleware.RejectVideoTaskSpendingDenial(c) {
			return
		}
	}
	if h.gateway != nil {
		reqLog := requestLogger(c, "handler.video_task.create", zap.Int64("user_id", subject.UserID), zap.Int64("api_key_id", key.ID), zap.String("model", model))
		// The existing moderation protocol accepts text and still images. A
		// source video is passed to fal only, never fetched as a still image.
		// Async submissions already audited this input. Avoid serializing the
		// same inline image again, while still running the account gate below.
		if !c.GetBool(securityAuditCompletedContextKey) {
			decision := h.gateway.checkSecurityAudit(c, reqLog, key, subject, service.ContentModerationProtocolOpenAIImages, model, mediaModerationBody(req))
			if decision != nil && !decision.AllowNextStage {
				h.gateway.openAISecurityAuditError(c, decision)
				return
			}
		}
		req.BeforeSubmit = func(accountID int64) error {
			if d := checkSelectedAccountModeration(c, accountID); d != nil && !d.AllowNextStage {
				return &accountModerationBlockedError{decision: d}
			}
			return nil
		}
		billing := h.gateway.billingCacheService
		if billing == nil || key.User == nil || h.gateway.concurrencyHelper == nil {
			writeVideoTaskServiceError(c, service.ErrVideoTaskTemporarilyUnavailable, "")
			return
		}
		streamStarted := false
		if output != "audio" {
			mediaRelease, acquired := h.gateway.acquireImageGenerationSlot(c, streamStarted)
			if !acquired {
				return
			}
			if mediaRelease != nil {
				defer mediaRelease()
			}
		}
		release, acquired := h.gateway.acquireResponsesUserSlot(c, subject.UserID, subject.Concurrency, false, &streamStarted, reqLog)
		if !acquired {
			return
		}
		if release != nil {
			defer release()
		}
		ctx := c.Request.Context()
		if err := billing.CheckBillingEligibility(ctx, key.User, key, key.Group, nil, service.VideoTaskQuotaPlatform(provider)); err != nil {
			status, code, message, retryAfter := billingErrorDetails(err)
			if retryAfter > 0 {
				c.Header("Retry-After", strconv.Itoa(retryAfter))
			}
			h.gateway.errorResponse(c, status, code, message)
			return
		}
	}

	task, err := h.tasks.Submit(c.Request.Context(), provider, req)
	if err != nil {
		var blocked *accountModerationBlockedError
		if errors.As(err, &blocked) {
			h.gateway.openAISecurityAuditError(c, blocked.decision)
			return
		}
		writeVideoTaskServiceError(c, err, task.ID)
		return
	}
	if imageFormat != "" {
		h.writeFalImage(c, task, imageFormat)
		return
	}
	writeVideoTaskAcknowledgment(c, task.ID)
}

func mediaModerationBody(req service.VideoTaskRequest) []byte {
	moderation := service.OpenAIImagesRequest{Prompt: req.Prompt}
	if source := req.ImageInput(); source != "" {
		moderation.InputImageURLs = []string{source}
	}
	return moderation.ModerationBody()
}

func writeVideoTaskAcknowledgment(c *gin.Context, id string) {
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"request_id": id})
}

func parseVideoTaskRequest(body []byte) (service.VideoTaskRequest, error) {
	var req service.VideoTaskRequest
	var fields map[string]json.RawMessage
	if !utf8.Valid(body) || json.Unmarshal(body, &fields) != nil || fields == nil {
		return req, errors.New("send a valid UTF-8 JSON object")
	}
	if _, conflict := requestmodel.ConflictingField("application/json", body); conflict {
		return req, errors.New("request body contains duplicate fields")
	}
	var image json.RawMessage
	for field, value := range fields {
		var dest any
		switch field {
		case "model":
			dest = &req.Model
		case "prompt":
			dest = &req.Prompt
		case "duration":
			dest = &req.Duration
		case "resolution":
			dest = &req.Resolution
		case "aspect_ratio":
			dest = &req.AspectRatio
		case "video_url":
			dest = &req.VideoURL
		case "image", "image_url":
			if image != nil {
				return req, errors.New("specify only one of image and image_url")
			}
			image = value
			continue
		default:
			return req, fmt.Errorf("unsupported media generation field %.64q", field)
		}
		if bytes.Equal(value, []byte("null")) || json.Unmarshal(value, dest) != nil {
			return req, fmt.Errorf("invalid value for %s", field)
		}
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return req, errors.New("prompt is required")
	}
	if _, specified := fields["duration"]; specified && req.Duration <= 0 {
		return req, errors.New("duration must be a positive integer")
	}
	if _, specified := fields["video_url"]; specified {
		if image != nil || !validTaskMediaURL(req.VideoURL) {
			return req, errors.New("video_url must be a single public HTTPS URL without an image")
		}
	}
	if image != nil {
		rawURL := strings.TrimSpace(videoTaskImageURL(image))
		if !validTaskMediaURL(rawURL) {
			return req, errors.New("image must contain a single public HTTPS URL")
		}
		req.ImageURL = rawURL
	}
	return req, nil
}

func validTaskMediaURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 8192 && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && !strings.ContainsAny(raw, " \\#") && (u.Port() == "" || u.Port() == "443") && !urlvalidator.IsBlockedHost(strings.TrimSuffix(u.Hostname(), "."))
}

func videoTaskImageURL(raw json.RawMessage) string {
	var imageURL string
	if json.Unmarshal(raw, &imageURL) == nil {
		return imageURL
	}
	var image map[string]json.RawMessage
	if json.Unmarshal(raw, &image) != nil {
		return ""
	}
	for key, value := range image {
		switch key {
		case "url", "image_url":
		case "type":
			var imageType string
			if json.Unmarshal(value, &imageType) != nil || imageType != "image_url" {
				return ""
			}
		default:
			return ""
		}
	}
	if direct, ok := image["url"]; ok {
		if _, conflict := image["image_url"]; conflict || json.Unmarshal(direct, &imageURL) != nil {
			return ""
		}
		return imageURL
	}
	legacy := image["image_url"]
	if json.Unmarshal(legacy, &imageURL) == nil {
		return imageURL
	}
	var nested map[string]json.RawMessage
	if json.Unmarshal(legacy, &nested) == nil && len(nested) == 1 && json.Unmarshal(nested["url"], &imageURL) == nil {
		return imageURL
	}
	return ""
}

func videoTaskIdentity(c *gin.Context) (*service.APIKey, middleware.AuthSubject, bool) {
	key, _ := middleware.GetAPIKeyFromContext(c)
	subject, found := middleware.GetAuthSubjectFromContext(c)
	if key == nil || key.ID <= 0 || !found || subject.UserID <= 0 || (key.UserID > 0 && key.UserID != subject.UserID) {
		videoTaskError(c, http.StatusUnauthorized, "authentication_error", "", "Invalid API key", "")
		return nil, subject, false
	}
	if key.GroupID == nil || *key.GroupID <= 0 {
		writeVideoTaskServiceError(c, service.ErrVideoTaskNotFound, "")
		return nil, subject, false
	}
	return key, subject, true
}

func (h *VideoTaskHandler) lookup(c *gin.Context) (videotask.Task, bool) {
	key, subject, ok := videoTaskIdentity(c)
	if !ok {
		return videotask.Task{}, false
	}
	id := strings.TrimSpace(c.Param("request_id"))
	if id == "" {
		videoTaskError(c, http.StatusBadRequest, "invalid_request_error", "", "request_id is required", "")
		return videotask.Task{}, false
	}
	if !videotask.IsID(id) {
		writeVideoTaskServiceError(c, service.ErrVideoTaskNotFound, "")
		return videotask.Task{}, false
	}
	if h == nil || h.tasks == nil {
		writeVideoTaskServiceError(c, service.ErrVideoTaskTemporarilyUnavailable, "")
		return videotask.Task{}, false
	}
	task, err := h.tasks.Get(c.Request.Context(), id, subject.UserID, key.ID, *key.GroupID)
	if err != nil {
		writeVideoTaskServiceError(c, err, "")
		return videotask.Task{}, false
	}
	if strings.HasPrefix(c.FullPath(), "/v1/media/") != (task.MediaType == "image" || task.MediaType == "audio") {
		writeVideoTaskServiceError(c, service.ErrVideoTaskNotFound, "")
		return videotask.Task{}, false
	}
	setOpsRequestContext(c, task.Model, false)
	return task, true
}

func (h *VideoTaskHandler) Status(c *gin.Context) {
	task, ok := h.lookup(c)
	if !ok {
		return
	}
	response := gin.H{"request_id": task.ID, "model": task.Model, "status": "pending"}
	switch task.State {
	case "succeeded":
		prefix := ""
		if strings.HasPrefix(c.Request.URL.Path, "/v1/") {
			prefix = "/v1"
		}
		duration := task.ActualDuration
		if duration <= 0 {
			duration = float64(task.Duration)
		}
		kind, collection := "video", "/videos/"
		if task.MediaType == "image" || task.MediaType == "audio" {
			kind, collection = task.MediaType, "/media/"
		}
		video := gin.H{"url": prefix + collection + url.PathEscape(task.ID) + "/content"}
		if kind == "video" || duration > 0 {
			video["duration"] = duration
		}
		if task.Width > 0 {
			video["width"] = task.Width
		}
		if task.Height > 0 {
			video["height"] = task.Height
		}
		if task.Resolution != "" {
			video["resolution"] = task.Resolution
		}
		response["status"], response[kind] = "done", video
	case "failed":
		response["status"] = "failed"
		message := "Generation failed"
		if task.ErrorCode == "provider_unavailable" {
			message = "The provider could not reach the model. Try again later."
		}
		response["error"] = gin.H{"code": firstNonEmptyString(task.ErrorCode, "generation_failed"), "message": message}
	case "unknown":
		response["status"] = "failed"
		response["error"] = gin.H{"code": "submission_unknown", "message": taskSubmissionUnknown}
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, response)
}

func (h *VideoTaskHandler) Content(c *gin.Context) {
	task, ok := h.lookup(c)
	if !ok {
		return
	}
	if task.State != "succeeded" {
		videoTaskError(c, http.StatusConflict, "invalid_request_error", taskCode(c, "not_ready"), "Generated content is not available", "")
		return
	}
	resp, err := h.tasks.OpenContent(c.Request.Context(), task, strings.TrimSpace(c.GetHeader("Range")))
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		writeVideoTaskServiceError(c, err, "")
		return
	}
	if resp == nil || resp.Body == nil {
		writeVideoTaskServiceError(c, service.ErrVideoTaskUpstream, "")
		return
	}
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		copyVideoTaskRangeHeaders(c, resp)
		videoTaskError(c, resp.StatusCode, "invalid_request_error", "range_not_satisfiable", "Requested range is not satisfiable", "")
		return
	}
	contentType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.Header.Get("Content-Type") == "" {
		contentType, err = "application/octet-stream", nil
	}
	validContentType := strings.HasPrefix(contentType, "video/") || contentType == "application/octet-stream" ||
		(resp.StatusCode == http.StatusPartialContent && contentType == "multipart/byteranges" && params["boundary"] != "")
	if task.MediaType == "image" || task.MediaType == "audio" {
		// Do not serve active documents such as SVG from the gateway origin.
		validContentType = contentType == "application/octet-stream" || task.MediaType == "audio" && strings.HasPrefix(contentType, "audio/") ||
			task.MediaType == "image" && (contentType == "image/png" || contentType == "image/jpeg" || contentType == "image/webp" || contentType == "image/avif" || contentType == "image/gif")
	}
	if (resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent) || err != nil || !validContentType {
		writeVideoTaskServiceError(c, service.ErrVideoTaskUpstream, "")
		return
	}

	copyVideoTaskRangeHeaders(c, resp)
	c.Header("Cache-Control", "private, no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Type", mime.FormatMediaType(contentType, params))
	if resp.ContentLength >= 0 {
		c.Header("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	c.Status(resp.StatusCode)
	service.MarkResponseCommitted(c)
	c.Writer.WriteHeaderNow()
	if _, err := io.Copy(c.Writer, resp.Body); err != nil && c.Request.Context().Err() == nil {
		requestLogger(c, "handler.video_task.content").Warn("video_task.content_stream_failed", zap.String("request_id", task.ID))
	}
}

func copyVideoTaskRangeHeaders(c *gin.Context, resp *http.Response) {
	for _, name := range []string{"Accept-Ranges", "Content-Range"} {
		if value := resp.Header.Get(name); value != "" {
			c.Header(name, value)
		}
	}
}

const taskSubmissionUnknown = "Submission outcome unknown. Check the request status before retrying."

// Retain the established machine-readable error codes on the video API.
func taskCode(c *gin.Context, suffix string) string {
	if strings.HasPrefix(c.FullPath(), "/v1/media/") || strings.Contains(c.Request.URL.Path, "/images/") {
		return "media_" + suffix
	}
	return "video_" + suffix
}

func writeVideoTaskServiceError(c *gin.Context, err error, id string) {
	switch {
	case errors.Is(err, service.ErrVideoGenerationDisabled):
		videoTaskError(c, http.StatusForbidden, "permission_error", "video_generation_disabled", service.ErrVideoGenerationDisabled.Error(), "")
	case errors.Is(err, service.ErrVideoModelPriceMissing):
		videoTaskError(c, http.StatusBadRequest, "invalid_request_error", taskCode(c, "price_missing"), "Configure a matching price for this model and output specification", "")
	case errors.Is(err, service.ErrVideoTaskInvalid):
		videoTaskError(c, http.StatusBadRequest, "invalid_request_error", "", "Invalid generation parameters for this model", "")
	case errors.Is(err, service.ErrVideoTaskNotFound):
		videoTaskError(c, http.StatusNotFound, "not_found_error", "", "Generation request not found", "")
	case errors.Is(err, service.ErrVideoTaskConflict):
		videoTaskError(c, http.StatusConflict, "invalid_request_error", "idempotency_conflict", service.ErrVideoTaskConflict.Error(), "")
	case errors.Is(err, service.ErrVideoTaskSubmitting):
		videoTaskError(c, http.StatusConflict, "api_error", "submission_in_progress", "Submission is still being recorded. Check the request status.", id)
	case errors.Is(err, service.ErrVideoTaskInsufficientBalance):
		videoTaskError(c, http.StatusForbidden, "billing_error", "insufficient_balance", "Insufficient balance for generation", "")
	case errors.Is(err, service.ErrVideoTaskKeyLimit):
		videoTaskError(c, http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", "Generation would exceed the API key spending limit", "")
	case errors.Is(err, service.ErrVideoTaskSubmissionUnknown):
		videoTaskError(c, http.StatusBadGateway, "upstream_error", "submission_unknown", taskSubmissionUnknown, id)
	case errors.Is(err, service.ErrVideoTaskUpstream):
		videoTaskError(c, http.StatusBadGateway, "upstream_error", "", "Media provider request failed", "")
	case errors.Is(err, service.ErrVideoTaskTemporarilyUnavailable):
		videoTaskError(c, http.StatusServiceUnavailable, "api_error", "", "Media generation is temporarily unavailable", "")
	default:
		videoTaskError(c, http.StatusInternalServerError, "api_error", "", "Media request failed", "")
	}
}

func videoTaskError(c *gin.Context, status int, errorType, code, message, id string) {
	payload := gin.H{"type": errorType, "message": message}
	if code != "" {
		payload["code"] = code
	}
	response := gin.H{"error": payload}
	if id != "" {
		response["request_id"] = id
		if strings.HasSuffix(c.Request.URL.Path, "/async") {
			// Async Images persists only the inner error. Keep the durable ID
			// available if the client must check an uncertain submission.
			payload["request_id"] = id
		}
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(status, response)
}
