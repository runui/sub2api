//go:build integration

package repository

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/falmodel"
	"github.com/Wei-Shaw/sub2api/internal/pkg/videotask"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/server/routes"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Replace external fal and object storage calls. Polling and settlement are
// performed by the same worker that runs in production, with real Redis and SQL.
type falImageQueue struct {
	service.HTTPUpstream
	mu             sync.Mutex
	posts          []string
	failNextUpload bool
}

const falIntegrationPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="

func (*falImageQueue) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != "https://v3.fal.media/out.png" || req.Header.Get("Authorization") != "" {
		return nil, fmt.Errorf("unexpected CDN request")
	}
	data, err := base64.StdEncoding.DecodeString(falIntegrationPNG)
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/png"}}, Body: io.NopCloser(bytes.NewReader(data))}, err
}

func (q *falImageQueue) Save(_ context.Context, _ string, mime string, data []byte) (string, error) {
	if mime != "image/png" || base64.StdEncoding.EncodeToString(data) != falIntegrationPNG {
		return "", fmt.Errorf("invalid stored image")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failNextUpload {
		q.failNextUpload = false
		return "", fmt.Errorf("object storage offline")
	}
	return "https://storage.example.org/result.png", nil
}

func (q *falImageQueue) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	var response string
	switch {
	case req.Method == http.MethodPost:
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		q.mu.Lock()
		q.posts = append(q.posts, string(body))
		id := fmt.Sprintf("job-%d", len(q.posts))
		q.mu.Unlock()
		var input struct{ Prompt string }
		if err := json.Unmarshal(body, &input); err != nil {
			return nil, err
		}
		if input.Prompt == "invalid output" {
			id = "invalid-output"
		}
		job := req.URL.String() + "/requests/" + id
		response = fmt.Sprintf(`{"request_id":%q,"status_url":%q,"response_url":%q}`, id, job+"/status", job)
	case strings.HasSuffix(req.URL.Path, "/status"):
		response = fmt.Sprintf(`{"request_id":%q,"status":"COMPLETED"}`, path.Base(path.Dir(req.URL.Path)))
	case path.Base(req.URL.Path) == "invalid-output":
		response = `{"images":[]}`
	default:
		response = `{"images":[{"url":"https://v3.fal.media/out.png","width":1024,"height":1024}]}`
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}, nil
}

func TestFalImagesGatewaySettlement(t *testing.T) {
	// Isolate the worker so it cannot claim pending jobs from other tests.
	db := newDefaultKeyTestDatabase(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	require.NoError(t, ApplyMigrations(ctx, db))
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	user := mustCreateUser(t, client, &service.User{Balance: 0.75})
	group := mustCreateGroup(t, client, &service.Group{Name: "art", Platform: service.PlatformComposite, RateMultiplier: 1})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, GroupID: &group.ID, Quota: 0.75})
	account := mustCreateAccount(t, client, &service.Account{Name: "images", Platform: service.PlatformFal, Type: service.AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "test-key", "model_mapping": map[string]string{"generate": "owner/art", "edit": "owner/edit"}}})
	accounts := NewAccountRepository(client, db, nil)
	require.NoError(t, accounts.BindGroups(ctx, account.ID, []int64{group.ID}))
	rules := domain.VideoModelBillingRules{}
	for _, endpoint := range []string{"owner/art", "owner/edit"} {
		p := falmodel.Profile{Endpoint: endpoint, Output: "image", PromptField: "prompt", ResultPath: "images.0", Options: falmodel.Options{ImageSizes: []string{"1024x1024"}}}
		if endpoint == "owner/edit" {
			p.ImageField, p.ImageArray = "image_urls", true
		}
		require.NoError(t, accounts.(service.FalProfileRepository).SaveFalProfile(ctx, p))
		rules[endpoint] = domain.VideoModelBillingRule{Unit: "generation", Rates: map[string]float64{"1024x1024": 0.25}}
	}
	require.NoError(t, client.Group.UpdateOneID(group.ID).SetAllowImageGeneration(true).SetVideoModelBillingRules(rules).Exec(ctx))
	routeRepo := NewCompositeModelRouteRepository(client)
	for public, target := range map[string]string{"public": "generate", "retouch": "edit"} {
		require.NoError(t, routeRepo.Create(ctx, &service.CompositeModelRoute{GroupID: group.ID, PublicModel: public, UpstreamModel: target,
			MatchType: service.CompositeRouteMatchExact, TargetPlatform: service.PlatformFal, Endpoint: service.CompositeRouteEndpointImages, Enabled: true}))
	}
	cfg := &config.Config{RunMode: config.RunModeStandard, Gateway: config.GatewayConfig{MaxBodySize: 1 << 20}}
	rdb := testRedis(t)
	resolver := service.NewCompositeRouteResolver(routeRepo)
	users, keyRepo := NewUserRepository(client, db), NewAPIKeyRepository(client, db)
	rates := NewUserGroupRateRepository(db)
	keys := service.NewAPIKeyService(keyRepo, users, NewGroupRepository(client, db), nil, rates, nil, cfg)
	billing := service.NewBillingCacheService(NewBillingCache(rdb), users, nil, keyRepo, nil, rates, cfg, nil)
	t.Cleanup(billing.Stop)
	concurrency := service.NewConcurrencyService(NewConcurrencyCache(rdb, 30, 60))
	gateway := service.NewGatewayService(accounts, nil, nil, nil, nil, nil, rates, nil, cfg, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, resolver, nil, nil)
	queue := &falImageQueue{failNextUpload: true}
	fal := service.ProvideFalVideoService(db, accounts, queue, NewVideoTaskBillingRepository(db), NewUsageLogRepository(client, db), billing, keys, concurrency, gateway)
	t.Cleanup(fal.Stop)
	images := handler.NewOpenAIGatewayHandler(nil, concurrency, billing, keys, nil, nil, nil, nil, cfg)
	tasks := handler.NewVideoTaskHandler(service.ProvideVideoTaskService(db, fal), images)
	uploader := service.NewImageResultUploader(queue, "art", 1024, &http.Client{Transport: queue})
	async := handler.NewAsyncImageHandler(service.NewImageTaskServiceWithUploader(NewImageTaskStore(rdb), uploader, time.Hour, time.Minute), images)
	r := gin.New()
	routes.RegisterGatewayRoutes(r, &handler.Handlers{VideoTask: tasks, OpenAIGateway: images, AsyncImage: async}, middleware.NewAPIKeyAuthMiddleware(keys, nil, cfg), keys, nil, nil, nil, resolver, cfg)
	post := func(path, contentType, id string, data []byte, want int) string {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+key.Key)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Idempotency-Key", id)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, want, w.Code, w.Body.String())
		if want == http.StatusOK {
			require.Contains(t, w.Body.String(), "https://v3.fal.media/out.png")
		} else if want == http.StatusBadRequest {
			require.Contains(t, w.Body.String(), "media_price_missing")
		} else if want == http.StatusBadGateway {
			require.Contains(t, w.Body.String(), "invalid_image_output")
		} else if want == http.StatusAccepted {
			return w.Header().Get("Location")
		}
		return w.Header().Get("X-Media-Request-Id")
	}
	// A direct account mapping must reach the same price gate without a route.
	// Only the explicit pixel pair is priced, so auto must not submit a job.
	post("/v1/images/generations", "application/json", "missing-price", []byte(`{"model":"generate","prompt":"sea"}`), http.StatusBadRequest)
	generate := []byte(`{"model":"public","prompt":"sea","size":"1024x1024"}`)
	id := post("/v1/images/generations", "application/json", "one", generate, 200)
	require.True(t, videotask.IsID(id))
	// A completed queue item with no image must release its hold before the
	// synchronous response. Replaying the failure must not enqueue it again.
	bad := []byte(`{"model":"public","prompt":"invalid output","size":"1024x1024"}`)
	failedID := post("/v1/images/generations", "application/json", "bad", bad, http.StatusBadGateway)
	require.True(t, videotask.IsID(failedID))
	require.Equal(t, failedID, post("/v1/images/generations", "application/json", "bad", bad, http.StatusBadGateway))
	var released bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT t.state='failed' AND t.billing_state='released'
		AND u.balance=0.50 AND u.frozen_balance=0 AND k.quota_used=0.25
		AND NOT EXISTS (SELECT 1 FROM usage_logs WHERE request_id=t.id)
		FROM video_tasks t JOIN users u ON t.user_id=u.id JOIN api_keys k ON t.api_key_id=k.id WHERE t.id=$1`, failedID).Scan(&released))
	require.True(t, released)
	var b bytes.Buffer
	form := multipart.NewWriter(&b)
	require.NoError(t, form.WriteField("model", "retouch"))
	require.NoError(t, form.WriteField("prompt", "night"))
	require.NoError(t, form.WriteField("size", "1024x1024"))
	part, err := form.CreateFormFile("image", "input.png")
	require.NoError(t, err)
	data, err := base64.StdEncoding.DecodeString(falIntegrationPNG)
	require.NoError(t, err)
	_, err = part.Write(data)
	require.NoError(t, err)
	require.NoError(t, form.Close())
	get := func(url string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		req.Header.Set("Authorization", "Bearer "+key.Key)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	asyncEdit := func() service.ImageTask {
		t.Helper()
		poll := post("/v1/images/edits/async", form.FormDataContentType(), "async-edit", b.Bytes(), http.StatusAccepted)
		require.True(t, strings.HasPrefix(poll, "/v1/images/tasks/imgtask_"))
		var result service.ImageTask
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			w := get(poll)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var current service.ImageTask
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &current))
			require.NotEqual(t, service.ImageTaskStatusProcessing, current.Status)
			result = current
		}, 12*time.Second, 150*time.Millisecond)
		return result
	}
	// Storage is unavailable on the first upload. The already settled image
	// remains readable, and a replay only retries the transfer to storage.
	offline := asyncEdit()
	require.Equal(t, service.ImageTaskStatusFailed, offline.Status)
	require.Contains(t, string(offline.Error), "object storage")
	require.True(t, videotask.IsID(offline.MediaRequestID))
	status := get("/v1/media/" + offline.MediaRequestID)
	require.Equal(t, http.StatusOK, status.Code, status.Body.String())
	require.Contains(t, status.Body.String(), `"status":"done"`)
	require.Contains(t, status.Body.String(), "/v1/media/"+offline.MediaRequestID+"/content")
	result := asyncEdit()
	require.Equal(t, service.ImageTaskStatusCompleted, result.Status, string(result.Error))
	require.NotEqual(t, offline.TaskID, result.TaskID)
	require.Equal(t, offline.MediaRequestID, result.MediaRequestID)
	require.Equal(t, "https://storage.example.org/result.png", result.ImageURL)
	raw, err := rdb.Get(ctx, imageTaskKey(result.TaskID)).Result()
	require.NoError(t, err)
	require.NotContains(t, raw, falIntegrationPNG)
	require.NotContains(t, raw, "v3.fal.media")
	edit := post("/images/edits", form.FormDataContentType(), "two", b.Bytes(), 200)
	// Both balance and key quota are now spent. Only an owned replay can pass.
	require.Equal(t, id, post("/images/generations", "application/json", "one", generate, 200))
	require.Equal(t, edit, post("/v1/images/edits", form.FormDataContentType(), "two", b.Bytes(), 200))
	post("/images/generations", "application/json", "one", []byte(`{"model":"public","prompt":"changed","size":"1024x1024"}`), http.StatusConflict)
	post("/v1/images/generations", "application/json", "three", generate, http.StatusTooManyRequests)
	post("/v1/images/generations", "application/json", "four", []byte(`{"model":"gpt-image-1","prompt":"sea"}`), http.StatusTooManyRequests)
	post("/v1/images/generations/async", "application/json", "one", generate, http.StatusTooManyRequests)
	queue.mu.Lock()
	defer queue.mu.Unlock()
	require.Len(t, queue.posts, 4) // Three generated images and one failed job.
	require.JSONEq(t, `{"prompt":"sea","image_size":{"width":1024,"height":1024}}`, queue.posts[0])
	require.JSONEq(t, `{"prompt":"night","image_size":{"width":1024,"height":1024},"image_urls":["data:image/png;base64,`+falIntegrationPNG+`"]}`, queue.posts[2])
	require.JSONEq(t, queue.posts[2], queue.posts[3])
	for requestID, model := range map[string]string{id: "public", edit: "retouch", result.MediaRequestID: "retouch"} {
		var count int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_logs l JOIN video_tasks t ON t.id=l.request_id
			WHERE t.id=$1 AND t.model=$2 AND t.billing_state='captured' AND l.requested_model=$2 AND l.image_count=1
			AND l.inbound_endpoint=t.inbound_endpoint AND l.actual_cost=0.25 AND l.billing_tier='1024x1024'`, requestID, model).Scan(&count))
		require.Equal(t, 1, count)
	}
	var inbound string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT inbound_endpoint FROM video_tasks WHERE id=$1`, result.MediaRequestID).Scan(&inbound))
	require.Equal(t, "/v1/images/edits/async", inbound)
}
