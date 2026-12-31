package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/videotask"
	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const falResultURL = "https://v3.fal.media/generated/image.png"
const falPNG = "\x89PNG\r\n\x1a\ncontent"

func completedFalImage() videotask.Task {
	return videotask.Task{ID: videotask.NewID(), Provider: service.PlatformFal, MediaType: "image", State: "succeeded", ResultURL: falResultURL, CreatedAt: time.Unix(123, 0)}
}

func TestFalImagesAdmissionBeforeSubmit(t *testing.T) {
	store := &asyncImageMemoryStore{tasks: map[string]*service.ImageTaskRecord{}}
	async := NewAsyncImageHandler(service.NewImageTaskServiceWithUploader(store, nil, time.Hour, time.Minute), nil)
	media := &VideoTaskHandler{tasks: &videoTaskTestTasks{}}
	for _, suffix := range []string{"", "/async"} {
		for _, tc := range []struct {
			name   string
			status int
			change func(*service.APIKey, *http.Request)
		}{
			{"disabled", 403, func(k *service.APIKey, _ *http.Request) { k.Group.AllowImageGeneration = false }},
			{"expired", 403, func(k *service.APIKey, _ *http.Request) { k.Status = service.StatusAPIKeyExpired }},
			{"subscription", 400, func(k *service.APIKey, _ *http.Request) {
				k.Group.SubscriptionType = service.SubscriptionTypeSubscription
			}},
			{"duplicate key", 400, func(_ *service.APIKey, r *http.Request) { r.Header.Add("Idempotency-Key", "second") }},
		} {
			c, w, key := videoTaskTestContext(http.MethodPost, "/v1/images/generations"+suffix, strings.NewReader(`{"model":"art","prompt":"cat"}`))
			key.Group.AllowImageGeneration = true
			c.Request.Header.Set("Idempotency-Key", "first")
			tc.change(key, c.Request)
			if suffix == "" {
				media.FalImages(c)
			} else {
				async.SubmitFal(c, media)
			}
			require.Equal(t, tc.status, w.Code, "%s%s: %s", tc.name, suffix, w.Body.String())
		}
	}
	require.Empty(t, store.tasks)
}

func TestFalImagesWaitForSettlementAndReplay(t *testing.T) {
	task := completedFalImage()
	var submissions, polls int
	h := &VideoTaskHandler{tasks: &videoTaskTestTasks{
		replay: func(req service.VideoTaskRequest) (videotask.Task, bool, error) {
			require.Equal(t, "original", req.IdempotencyKey)
			return task, submissions != 0, nil
		},
		submit: func(req service.VideoTaskRequest) (videotask.Task, error) {
			submissions++
			require.Equal(t, "/v1/images/edits", req.InboundEndpoint)
			require.Equal(t, "https://img.example.org/source", req.ImageInput())
			pending := task
			pending.State = "pending_success"
			return pending, nil
		},
		get: func(id string, user, key, group int64) (videotask.Task, error) {
			polls++
			require.Equal(t, task.ID, id)
			require.Equal(t, []int64{7, 8, 9}, []int64{user, key, group})
			return task, nil
		},
		open: func(got videotask.Task, requestedRange string) (*http.Response, error) {
			require.Equal(t, task.ID, got.ID)
			require.Empty(t, requestedRange)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(falPNG))}, nil
		},
	}}
	for _, format := range []string{"url", "b64_json"} {
		c, w, key := videoTaskTestContext(http.MethodPost, "/images/edits", strings.NewReader(`{"model":"art","prompt":"blue sky","image":"https://img.example.org/source","response_format":"`+format+`"}`))
		key.Group.AllowImageGeneration, key.Group.AllowVideoGeneration = true, false
		c.Request.Header.Set("Idempotency-Key", "original")
		h.FalImages(c)
		require.Equal(t, 200, w.Code, w.Body.String())
		require.Equal(t, task.ID, w.Header().Get("X-Media-Request-Id"))
		value := falResultURL
		if format == "b64_json" {
			value = base64.StdEncoding.EncodeToString([]byte(falPNG))
		}
		require.JSONEq(t, `{"created":123,"data":[{"`+format+`":"`+value+`"}]}`, w.Body.String())
	}
	require.Equal(t, 1, polls)
	require.Equal(t, 1, submissions)
}

func TestFalImagesFailureAndTimeout(t *testing.T) {
	for _, tc := range []struct {
		state  string
		status int
		code   string
	}{
		{"failed", 502, "generation_failed"}, {"unknown", 502, "submission_unknown"},
		{"queued", 504, "media_pending"}, {"succeeded", 502, "media_download_failed"},
	} {
		task := completedFalImage()
		task.State = tc.state
		h := &VideoTaskHandler{tasks: &videoTaskTestTasks{open: func(videotask.Task, string) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("<html>failed</html>"))}, nil
		}}}
		c, w, _ := videoTaskTestContext(http.MethodPost, "/v1/images/generations", nil)
		if tc.state == "queued" {
			ctx, cancel := context.WithCancel(c.Request.Context())
			cancel()
			c.Request = c.Request.WithContext(ctx)
		}
		h.writeFalImage(c, task, "b64_json")
		require.Equal(t, tc.status, w.Code)
		require.Contains(t, w.Body.String(), tc.code)
		require.Contains(t, w.Body.String(), task.ID)
		require.NotContains(t, w.Body.String(), task.ResultURL)
	}
}

type falImageStorageStub struct{}

func (falImageStorageStub) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != falResultURL || req.Header.Get("Authorization") != "" {
		return nil, errors.New("unexpected image download")
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/png"}}, Body: io.NopCloser(strings.NewReader(falPNG))}, nil
}

func (falImageStorageStub) Save(_ context.Context, _ string, mime string, data []byte) (string, error) {
	if mime != "image/png" || string(data) != falPNG {
		return "", errors.New("unexpected uploaded content")
	}
	return "https://storage.example.org/result.png", nil
}

func TestFalImagesAuditAndAsyncStorage(t *testing.T) {
	for _, block := range []bool{true, false} {
		store := &asyncImageMemoryStore{tasks: map[string]*service.ImageTaskRecord{}}
		uploader := service.NewImageResultUploader(falImageStorageStub{}, "test", 1024, &http.Client{Transport: falImageStorageStub{}})
		tasks := service.NewImageTaskServiceWithUploader(store, uploader, time.Hour, time.Minute)
		engine := blockingHandlerPromptEngine()
		if !block {
			engine.decision = &securityaudit.PromptDecision{Kind: securityaudit.DecisionAllow, AllowNextStage: true}
		}
		billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, &config.Config{RunMode: config.RunModeSimple}, nil)
		t.Cleanup(billing.Stop)
		gateway := &OpenAIGatewayHandler{billingCacheService: billing, securityAuditCoordinator: securityaudit.NewCoordinator(nil, engine),
			concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(&helperConcurrencyCacheStub{userSeq: []bool{true}}), SSEPingFormatNone, 0)}
		h := NewAsyncImageHandler(tasks, gateway)
		media := &VideoTaskHandler{gateway: gateway, tasks: &videoTaskTestTasks{submit: func(req service.VideoTaskRequest) (videotask.Task, error) {
			if req.InboundEndpoint != "/v1/images/edits/async" || req.Model != "art" || req.BeforeSubmit == nil || req.BeforeSubmit(12) != nil {
				return videotask.Task{}, service.ErrVideoTaskInvalid
			}
			task := completedFalImage()
			return task, req.OnTaskRecorded(task.ID)
		}}}
		r := gin.New()
		r.Use(securityAuditMediaTestMiddleware)
		r.POST("/images/edits/async", func(c *gin.Context) { h.SubmitFal(c, media) })
		r.GET("/images/tasks/:task_id", h.Get)
		const source = "https://img.example.org/source"
		req := httptest.NewRequest(http.MethodPost, "/images/edits/async", strings.NewReader(`{"model":"art","prompt":"watercolor","image":"`+source+`","response_format":"b64_json"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if block {
			require.Equal(t, 403, w.Code)
			require.Empty(t, store.tasks)
		} else {
			require.Equal(t, 202, w.Code, w.Body.String())
			var accepted service.ImageTask
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &accepted))
			require.Equal(t, "/images/tasks/"+accepted.TaskID, w.Header().Get("Location"))
			require.Eventually(t, func() bool {
				got, err := store.Get(context.Background(), accepted.TaskID)
				return err == nil && got.Status != service.ImageTaskStatusProcessing
			}, time.Second, 10*time.Millisecond)
			poll := httptest.NewRecorder()
			r.ServeHTTP(poll, httptest.NewRequest(http.MethodGet, w.Header().Get("Location"), nil))
			require.Equal(t, 200, poll.Code)
			require.Contains(t, poll.Body.String(), `"media_request_id":"vidtask_`)
			require.Contains(t, poll.Body.String(), "https://storage.example.org/result.png")
			require.NotContains(t, poll.Body.String(), falResultURL)
			require.NotContains(t, poll.Body.String(), "b64_json")
		}
		count, _, requests := engine.snapshot()
		require.Equal(t, 1, count)
		require.JSONEq(t, `{"prompt":"watercolor","images":[{"image_url":"`+source+`"}]}`, string(requests[0].Body))
	}
}

func TestFalImagesAsyncRetainsNormalizedInput(t *testing.T) {
	const limit = 1 << 20
	budget := pkghttputil.NewBodyMemoryBudget(limit)
	store := &asyncImageMemoryStore{tasks: map[string]*service.ImageTaskRecord{}}
	async := NewAsyncImageHandler(service.NewImageTaskServiceWithUploader(store, nil, time.Hour, time.Minute), nil)
	source := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(falPNG+strings.Repeat("a", 4096)))
	proceed := make(chan struct{})
	media := &VideoTaskHandler{tasks: &videoTaskTestTasks{submit: func(req service.VideoTaskRequest) (videotask.Task, error) {
		<-proceed // Check the reservation after the HTTP handler returns.
		if req.ImageInput() != source {
			return videotask.Task{}, service.ErrVideoTaskInvalid
		}
		if err := req.OnTaskRecorded("vidtask_123"); err != nil {
			return videotask.Task{}, err
		}
		return videotask.Task{ID: "vidtask_123"}, service.ErrVideoTaskSubmissionUnknown
	}}}
	r := gin.New()
	r.Use(middleware.RequestBodyLimit(limit, budget), securityAuditMediaTestMiddleware)
	r.POST("/images/edits/async", func(c *gin.Context) { async.SubmitFal(c, media) })
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/images/edits/async", strings.NewReader(`{"model":"art","prompt":"edit","image":"`+source+`"}`))
	r.ServeHTTP(w, req)
	ctx, release := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), budget)
	defer release()
	err := pkghttputil.ReserveRequestBodyMemory(ctx, limit-int64(len(source))+1)
	close(proceed)
	require.Equal(t, 202, w.Code, w.Body.String())
	require.ErrorIs(t, err, pkghttputil.ErrRequestBodyMemoryBudget)
	var accepted service.ImageTask
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &accepted))
	require.Eventually(t, func() bool {
		got, err := store.Get(ctx, accepted.TaskID)
		return err == nil && got.Status == service.ImageTaskStatusFailed && got.MediaRequestID == "vidtask_123" && strings.Contains(string(got.Error), `"request_id":"vidtask_123"`)
	}, time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return pkghttputil.ReserveRequestBodyMemory(ctx, limit) == nil }, time.Second, 10*time.Millisecond)
}
