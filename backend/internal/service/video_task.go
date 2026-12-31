package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/videotask"
	"github.com/Wei-Shaw/sub2api/internal/util/urlvalidator"
	"go.uber.org/zap"
)

var (
	ErrVideoTaskInvalid                = errors.New("invalid video request")
	ErrVideoGenerationDisabled         = errors.New("video generation is not enabled for this group")
	ErrVideoModelPriceMissing          = errors.New("configure a matching video price for this model and output spec")
	ErrVideoTaskNotFound               = errors.New("video request not found")
	ErrVideoTaskConflict               = errors.New("idempotency key already used for a different request")
	ErrVideoTaskSubmitting             = errors.New("video submission is still being recorded; check the request status")
	ErrVideoTaskUpstream               = errors.New("video upstream request failed")
	ErrVideoTaskSubmissionUnknown      = errors.New("video submission outcome unknown; do not resubmit automatically")
	ErrVideoTaskTemporarilyUnavailable = errors.New("video is temporarily unavailable")
	ErrVideoTaskInsufficientBalance    = errors.New("insufficient balance for video generation")
)

type VideoTaskRequest struct {
	MediaType, VideoURL                      string
	InboundEndpoint, ImageSize, OutputFormat string
	// Only the Images parser can populate this validated inline upload.
	inlineImage                                                      string
	BeforeSubmit                                                     func(accountID int64) error  `json:"-"`
	OnTaskRecorded                                                   func(requestID string) error `json:"-"`
	UserID, APIKeyID, GroupID, SubscriptionID                        int64
	Model, Prompt, ImageURL, Resolution, AspectRatio, IdempotencyKey string
	RoutingModel                                                     string
	Duration                                                         int
	APIKey                                                           *APIKey
	Subscription                                                     *UserSubscription
}

func (req VideoTaskRequest) output() string { return firstNonEmpty(req.MediaType, "video") }

type VideoTaskBilling interface {
	Reserve(context.Context, videotask.Task) error
	Settle(context.Context, videotask.Task, bool) error
}

type videoTaskInput struct {
	Prompt      string `json:"prompt"`
	ImageURL    string `json:"image_url,omitempty"`
	Duration    int    `json:"duration,omitempty"`
	Resolution  string `json:"resolution,omitempty"`
	AspectRatio string `json:"aspect_ratio,omitempty"`
}

type videoTaskReader interface {
	Get(context.Context, string) (videotask.Task, error)
	GetByIdempotencyKey(context.Context, int64, int64, int64, string) (videotask.Task, error)
}

type videoTaskExecutor interface {
	Submit(context.Context, VideoTaskRequest) (videotask.Task, error)
	OpenContent(context.Context, videotask.Task, string) (*http.Response, error)
}

// VideoTaskService owns the public task lifecycle. Providers handle their own upstream protocols.
type VideoTaskService struct {
	store     videoTaskReader
	executors map[string]videoTaskExecutor
}

func (s *VideoTaskService) SupportsProvider(provider string) bool {
	return s.executors[provider] != nil
}

func (s *VideoTaskService) Submit(ctx context.Context, provider string, req VideoTaskRequest) (videotask.Task, error) {
	executor := s.executors[provider]
	if executor == nil {
		return videotask.Task{}, ErrVideoTaskTemporarilyUnavailable
	}
	return executor.Submit(ctx, req)
}

func (s *VideoTaskService) Replay(ctx context.Context, req VideoTaskRequest) (videotask.Task, bool, error) {
	return replayVideoTask(ctx, s.store, req)
}

func (s *VideoTaskService) OpenContent(ctx context.Context, task videotask.Task, rangeHeader string) (*http.Response, error) {
	// A task keeps the original provider even after its model mapping changes.
	executor := s.executors[task.Provider]
	if executor == nil {
		return nil, ErrVideoTaskTemporarilyUnavailable
	}
	return executor.OpenContent(ctx, task, rangeHeader)
}

func (s *VideoTaskService) Get(ctx context.Context, id string, userID, keyID, groupID int64) (videotask.Task, error) {
	task, err := s.store.Get(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (task.UserID != userID || task.APIKeyID != keyID || task.GroupID != groupID)) {
		return videotask.Task{}, ErrVideoTaskNotFound
	}
	if err != nil {
		return videotask.Task{}, ErrVideoTaskTemporarilyUnavailable
	}
	return task, nil
}

func validateVideoTaskInput(req VideoTaskRequest) (videoTaskInput, error) {
	input := videoTaskInput{Prompt: req.Prompt, ImageURL: req.ImageURL, Duration: req.Duration, Resolution: req.Resolution, AspectRatio: req.AspectRatio}
	// Schema limits are character counts. A Chinese prompt can span several
	// bytes per character even though it fits the provider's maxLength.
	if strings.TrimSpace(input.Prompt) == "" || utf8.RuneCountInString(input.Prompt) > 32768 || len(req.IdempotencyKey) > 128 || strings.ContainsAny(req.IdempotencyKey, "\r\n\x00") {
		return input, fmt.Errorf("%w: invalid prompt or Idempotency-Key", ErrVideoTaskInvalid)
	}
	for _, raw := range []string{input.ImageURL, req.VideoURL} {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || len(raw) > 8192 || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, " \\#") || (u.Port() != "" && u.Port() != "443") || urlvalidator.IsBlockedHost(strings.TrimSuffix(u.Hostname(), ".")) {
			return input, fmt.Errorf("%w: media must be a public HTTPS URL", ErrVideoTaskInvalid)
		}
	}
	if req.inlineImage != "" {
		if req.output() != "image" || input.ImageURL != "" || req.VideoURL != "" {
			return input, ErrVideoTaskInvalid
		}
		input.ImageURL = req.inlineImage
	}
	return input, nil
}

func (req VideoTaskRequest) ImageInput() string { return firstNonEmpty(req.inlineImage, req.ImageURL) }

func replayVideoTask(ctx context.Context, store videoTaskReader, req VideoTaskRequest) (videotask.Task, bool, error) {
	var empty videotask.Task
	if req.IdempotencyKey == "" {
		return empty, false, nil
	}
	task, err := store.GetByIdempotencyKey(ctx, req.UserID, req.APIKeyID, req.GroupID, req.IdempotencyKey)
	if errors.Is(err, sql.ErrNoRows) {
		return empty, false, nil
	}
	if err != nil {
		return empty, false, ErrVideoTaskTemporarilyUnavailable
	}
	fingerprint, err := videoTaskRequestFingerprint(req)
	if err != nil || task.Fingerprint != fingerprint {
		return empty, false, ErrVideoTaskConflict
	}
	if req.OnTaskRecorded != nil && req.OnTaskRecorded(task.ID) != nil {
		return task, true, ErrVideoTaskTemporarilyUnavailable
	}
	return task, true, videoTaskReplayError(task)
}

func videoTaskRequestFingerprint(req VideoTaskRequest) (string, error) {
	// Hash the original inputs, not defaults from a mutable profile.
	input, err := validateVideoTaskInput(req)
	if req.InboundEndpoint != "" {
		// Include all generation options but ignore the client's download format.
		payload, _ := json.Marshal([]string{req.InboundEndpoint, req.Model, req.ImageSize, req.OutputFormat, videoTaskFingerprint(req.Model, input)})
		return fmt.Sprintf("v3:%x", sha256.Sum256(payload)), err
	}
	// Keep historical video fingerprints stable, while preventing cross-media
	// replay and reuse of a key with a different editing source.
	if req.output() != "video" || req.VideoURL != "" {
		payload, _ := json.Marshal([]string{req.output(), req.Model, req.VideoURL, videoTaskFingerprint(req.Model, input)})
		return fmt.Sprintf("v2:%x", sha256.Sum256(payload)), err
	}
	return videoTaskFingerprint(req.Model, input), err
}

func videoTaskReplayError(task videotask.Task) error {
	if task.State == "submitting" {
		return ErrVideoTaskSubmitting
	}
	return nil
}

func videoTaskFingerprint(model string, input videoTaskInput) string {
	payload, _ := json.Marshal(input) // Input consists exclusively of strings and integers.
	// Idempotency describes the client input, not current routing or pricing.
	// Preserve the original byte sequence without copying an inline image again.
	hash := sha256.New()
	hash.Write([]byte(model + "\x00"))
	hash.Write(payload)
	return "v1:" + hex.EncodeToString(hash.Sum(nil))
}

func settleVideoTask(ctx context.Context, billing VideoTaskBilling, usage UsageLogRepository, cache *BillingCacheService, keys *APIKeyService, t videotask.Task, success bool, upstreamID string) error {
	if err := billing.Settle(ctx, t, success); err != nil {
		return err
	}
	invalidateVideoTaskBalance(ctx, cache, keys, t.UserID)
	if success && cache != nil {
		_ = cache.InvalidateAPIKeyRateLimit(ctx, t.APIKeyID)
	}
	if !success {
		return nil
	}
	_, err := usage.Create(ctx, NewMediaTaskUsageLog(t, upstreamID))
	var sqlState interface{ SQLState() string }
	if errors.As(err, &sqlState) && sqlState.SQLState() == "23503" {
		// A hard-deleted account or key can prevent recording usage after capture.
		// Keep the durable task and committed settlement usable for reconciliation.
		logger.L().Warn("video_task.usage_owner_deleted", zap.String("task_id", t.ID))
		return nil
	}
	return err
}

// NewMediaTaskUsageLog uses the settled task snapshot. Size metadata describes
// the output for reporting and cannot change the amount reserved at submission.
func NewMediaTaskUsageLog(t videotask.Task, upstreamID string) *UsageLog {
	cost := t.QuotedAmountUSD
	// The task retains the complete routing and price snapshot. usage_logs has
	// narrower columns, so a long fal ID must not strand a captured task in
	// pending_success while the worker retries the same insert.
	model, upstream := trimRunes(t.Model, 100), trimRunes(t.Endpoint, 100)
	endpoint := trimRunes(t.Endpoint, 128)
	media := firstNonEmpty(t.MediaType, "video")
	var mode, path string
	log := &UsageLog{UserID: t.UserID, APIKeyID: t.APIKeyID, AccountID: t.AccountID, GroupID: &t.GroupID,
		RequestID: t.ID, Model: model, RequestedModel: model, UpstreamModel: &upstream, InboundEndpoint: &path,
		UpstreamEndpoint: &endpoint, TotalCost: cost, ActualCost: cost, RateMultiplier: 1, BillingType: BillingTypeBalance,
		BillingMode: &mode, MediaType: &media, CreatedAt: t.CreatedAt}
	switch media {
	case "image":
		mode, path = string(BillingModeImage), firstNonEmpty(t.InboundEndpoint, videotask.ImageGenerationPath)
		// usage_logs requires a canonical tier for every generated image, even
		// when fal offers no resolution selector or omits file dimensions.
		var dimensions []string
		if t.Width > 0 && t.Height > 0 {
			dimensions = []string{fmt.Sprintf("%dx%d", t.Width, t.Height)}
		}
		inputSize := falImageBillingSize(t.Resolution)
		size := ResolveImageBillingSize(inputSize, dimensions)
		log.TotalCost, log.RateMultiplier = t.QuotedBaseUSD, t.RateMultiplier
		log.ImageCount, log.ImageOutputCost = 1, log.TotalCost
		log.ImageSize, log.ImageSizeSource = &size.BillingSize, &size.Source
		log.ImageInputSize = optionalTrimmedStringPtr(t.Resolution)
		log.ImageOutputSize = optionalTrimmedStringPtr(size.OutputSize)
		log.ImageSizeBreakdown = size.Breakdown
		log.BillingTier = optionalTrimmedStringPtr(NormalizeImageBillingTierOrDefault(inputSize))
	case "audio":
		mode, path = string(BillingModePerRequest), videotask.AudioGenerationPath
	default:
		mode, path = string(BillingModeVideo), videotask.VideoGenerationPath
		log.VideoCount, log.VideoDurationSeconds = 1, &t.Duration
		// Preserve long provider enums outside the 10-character legacy column.
		if utf8.RuneCountInString(t.Resolution) > 10 {
			log.BillingTier = &t.Resolution
		} else {
			log.VideoResolution = &t.Resolution
		}
	}
	if upstreamID != "" {
		upstreamID = trimRunes(upstreamID, maxUsageUpstreamRequestIDLen)
		log.UpstreamRequestID = &upstreamID
	}
	return log
}

func invalidateVideoTaskBalance(ctx context.Context, cache *BillingCacheService, keys *APIKeyService, userID int64) {
	if cache != nil {
		_ = cache.InvalidateUserBalance(ctx, userID)
	}
	if keys != nil {
		keys.InvalidateAuthCacheByUserID(ctx, userID)
	}
}
