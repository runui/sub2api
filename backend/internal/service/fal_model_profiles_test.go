package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/falmodel"
	"github.com/Wei-Shaw/sub2api/internal/pkg/videotask"
	"github.com/stretchr/testify/require"
)

type falSchemaRepo struct {
	falVideoTestAccounts
	saved []falmodel.Profile
}

func (r *falSchemaRepo) ListModelAvailabilityCandidates(context.Context, *int64, []string, bool) ([]Account, error) {
	return []Account{*r.account}, nil
}
func (r *falSchemaRepo) ListFalProfiles(_ context.Context, ids []string) ([]falmodel.Profile, error) {
	return slices.DeleteFunc(slices.Clone(r.saved), func(p falmodel.Profile) bool { return ids != nil && !slices.Contains(ids, p.Endpoint) }), nil
}
func (r *falSchemaRepo) SaveFalProfile(_ context.Context, p falmodel.Profile) error {
	r.saved = []falmodel.Profile{p}
	return nil
}
func (r *falSchemaRepo) DeleteFalProfile(_ context.Context, _ string) error {
	r.saved = nil
	return nil
}

const falSchemaImage = `{"models":[{"endpoint_id":"minimax/h3-image/edit","metadata":{"status":"active","category":"image-to-image"},"openapi":{
 "info":{"x-fal-metadata":{"endpointId":"fal-ai/minimax-h3-image-cpu/edit"}},
 "paths":{
  "/fal-ai/minimax-h3-image-cpu/edit":{"post":{"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Input"}}}}}},
  "/fal-ai/minimax-h3-image-cpu/edit/requests/{request_id}":{"get":{"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Output"}}}}}}}
 },"components":{"schemas":{
 "Input":{"required":["prompt","image_urls"],"properties":{
  "image_urls":{"type":"array","items":{"type":"string"}},"prompt":{"type":"string","maxLength":32000},
  "image_size":{"anyOf":[{"type":"object"},{"type":"string","enum":["auto","square"]}],"default":"auto"},
  "num_images":{"type":"integer","minimum":1,"maximum":10},"sync_mode":{"type":"boolean"}}},
 "Output":{"properties":{"images":{"type":"array","items":{"$ref":"#/components/schemas/ImageFile"}}}},
 "ImageFile":{"properties":{"url":{"type":"string"}}}
 }}
}}]}`

func TestFalImageMappingToQueuedImage(t *testing.T) {
	const id = "minimax/h3-image/edit"
	ctx := context.Background()
	s, store, billing, usage, req := falVideoFixture()
	r := &falSchemaRepo{falVideoTestAccounts: s.accounts.(falVideoTestAccounts)}
	s.accounts = r
	s.gateway = falTestImageGateway()
	r.account.Credentials["model_mapping"] = map[string]any{req.Model: id, "duplicate": id, "movie": falVideoVeo31}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{falVideoJSON(falSchemaImage), falVideoJSON(falSchemaImage), falVideoJSON(falSchemaImage)}}
	admin := &AccountTestService{accountRepo: r, httpUpstream: upstream}
	gAdmin := &adminServiceImpl{accountRepo: r, accountTestService: admin}
	listing := &UpstreamModelCatalog{Capabilities: []UpstreamModelCapability{{ID: id, Status: "active", Category: "image-to-image"}}}
	catalog, err := admin.projectFalCatalog(ctx, listing)
	require.NoError(t, err)
	require.Equal(t, []string{id}, catalog.Models)
	require.False(t, catalog.Capabilities[0].CanImport)
	require.False(t, catalog.Capabilities[0].RequiresPrice)
	require.Empty(t, upstream.requests)
	require.NoError(t, gAdmin.prepareFalMappings(ctx, r.account))
	require.NoError(t, gAdmin.prepareFalMappings(ctx, r.account))
	require.Len(t, upstream.requests, 1)
	require.Len(t, r.saved, 1)
	r.account.Credentials["model_mapping"] = map[string]any{req.Model: id}
	require.Equal(t, "api.fal.ai", upstream.lastReq.URL.Host)
	require.Equal(t, id, upstream.lastReq.URL.Query().Get("endpoint_id"))
	require.Equal(t, "openapi-3.0", upstream.lastReq.URL.Query().Get("expand"))
	require.True(t, HTTPUpstreamRedirectsDisabled(upstream.lastReq.Context()))
	// H3 measures prompt length in characters, including multibyte input.
	profiles := falVideoRegistry{id: compileFalProfile(r.saved[0])}
	long := VideoTaskRequest{MediaType: "image", Prompt: strings.Repeat("海", 32000), ImageURL: "https://example.com/source.png"}
	_, _, _, err = prepareFalMedia(id, long, profiles)
	require.NoError(t, err)
	long.Prompt += "浪"
	_, _, _, err = prepareFalMedia(id, long, profiles)
	require.ErrorIs(t, err, ErrVideoTaskInvalid)
	_, err = admin.PreviewFalProfile(ctx, r.account, id)
	require.Error(t, err)
	require.Error(t, admin.SaveFalProfile(ctx, r.account, id, r.saved[0].Version(), falmodel.Options{MaxPromptChars: 100}))
	require.Equal(t, 32000, r.saved[0].Options.MaxPromptChars)
	_, err = admin.PreviewFalProfile(ctx, r.account, falVideoVeo31)
	require.Error(t, err)
	catalog, err = admin.projectFalCatalog(ctx, listing)
	require.NoError(t, err)
	require.Equal(t, []string{id}, catalog.Models)
	require.Equal(t, "fal_catalog", catalog.Capabilities[0].Source)
	require.Equal(t, []string{"image.generate"}, catalog.Capabilities[0].Operations)
	group := req.APIKey.Group
	group.Platform, group.AllowVideoGeneration, group.AllowImageGeneration = PlatformOpenAI, false, true
	group.ImageRateIndependent, group.ImageRateMultiplier = true, 2
	models, err := (&GatewayService{accountRepo: r}).GroupModels(ctx, group, group.Platform)
	require.NoError(t, err)
	require.Len(t, models, 1)
	require.Equal(t, req.Model, models[0].ID)
	require.Equal(t, []string{"text", "image"}, models[0].Capabilities.InputModalities)
	require.Equal(t, []string{"image.generate"}, models[0].Capabilities.Operations)
	local, err := (&GatewayService{accountRepo: r}).GroupMediaModels(ctx, group)
	require.NoError(t, err)
	require.Equal(t, models, local)
	req.MediaType, req.ImageURL = "image", "https://example.com/frame.png"
	group.ImagePrice2K = testPtrFloat64(.1)
	rules := domain.VideoModelBillingRules{id: {Unit: "generation", Rates: map[string]float64{"auto": .1}}}
	require.Error(t, gAdmin.validateMediaBillingRules(ctx, rules, nil))
	group.RequireOAuthOnly = true
	_, err = s.Submit(ctx, req)
	require.ErrorIs(t, err, ErrVideoTaskTemporarilyUnavailable)
	require.Empty(t, billing.reserved)
	group.RequireOAuthOnly = false
	const job = "https://queue.fal.run/fal-ai/minimax-h3-image-cpu/requests/job-1"
	s.transport = falVideoTestTransport{do: func(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		switch request.URL.String() {
		case "https://queue.fal.run/" + id:
			b, err := io.ReadAll(request.Body)
			require.NoError(t, err)
			require.JSONEq(t, `{"prompt":"a lighthouse at dusk","image_urls":["https://example.com/frame.png"],"image_size":"auto","num_images":1,"sync_mode":false}`, string(b))
			return falVideoJSON(`{"request_id":"job-1","status_url":"` + job + `/status","response_url":"` + job + `"}`), nil
		case job + "/status":
			return falVideoJSON(`{"request_id":"job-1","status":"COMPLETED"}`), nil
		case job:
			return falVideoJSON(`{"images":[{"url":"https://v3.fal.media/file.png","width":800,"height":600}]}`), nil
		}
		t.Fatalf("unexpected call: %s", request.URL)
		return nil, nil
	}}
	ack, err := s.Submit(ctx, req)
	require.NoError(t, err)
	require.Equal(t, "images.0", ack.ResultPath)
	require.Equal(t, .2, ack.QuotedAmountUSD)
	delete(r.account.Credentials, "model_mapping")
	group.ImagePrice2K = nil
	replay, err := s.Submit(ctx, req)
	require.NoError(t, err)
	require.Equal(t, ack.ID, replay.ID)
	req.MediaType = "video"
	_, err = s.Submit(ctx, req)
	require.ErrorIs(t, err, ErrVideoTaskConflict)
	require.NoError(t, advanceFalVideoFixture(ctx, t, s, store))
	require.NoError(t, advanceFalVideoFixture(ctx, t, s, store))
	require.Equal(t, "succeeded", store.task.State)
	require.Equal(t, []bool{true}, billing.settled)
	require.Len(t, usage.logs, 1)
	require.Equal(t, 1, usage.logs[0].ImageCount)
	require.Equal(t, "1K", *usage.logs[0].ImageSize)
	require.Equal(t, "800x600", *usage.logs[0].ImageOutputSize)
	require.Equal(t, "2K", *usage.logs[0].BillingTier)
	require.Equal(t, ack.QuotedAmountUSD, usage.logs[0].ActualCost)
	require.Zero(t, usage.logs[0].VideoCount)
	require.Equal(t, "image", *usage.logs[0].MediaType)
	require.Equal(t, "/v1/media/image/generations", *usage.logs[0].InboundEndpoint)
	models, err = (&GatewayService{accountRepo: r}).GroupModels(ctx, group, group.Platform)
	require.NoError(t, err)
	require.Empty(t, models)
}

func TestFalSchemaVideoOwnershipQuoteAndAudioIsolation(t *testing.T) {
	s, _, _, _, req := falVideoFixture()
	video := falmodel.Profile{Endpoint: "owner/next/image-to-video", Output: "video", ImageField: "start_image_url", ResultPath: "video", DurationEncoding: "seconds_suffix", Options: falmodel.Options{Durations: []int{6, 4}, Resolutions: []string{"768P", "480P"}}}
	audio := falmodel.Profile{Endpoint: "owner/voice", Output: "audio", PromptField: "text", ResultPath: "audio"}
	r := &falSchemaRepo{falVideoTestAccounts: s.accounts.(falVideoTestAccounts), saved: []falmodel.Profile{video, audio}}
	s.accounts = r
	r.account.Credentials["model_mapping"] = map[string]string{req.Model: video.Endpoint, "voice": audio.Endpoint}
	g := &GatewayService{accountRepo: r}
	ctx := context.Background()
	owner, err := g.resolveVideoModelOwnership(ctx, req.GroupID, req.Model)
	require.NoError(t, err)
	require.True(t, owner.Matched)
	require.Equal(t, PlatformFal, owner.TargetPlatform)
	owner, err = g.resolveVideoModelOwnership(ctx, req.GroupID, "voice")
	require.NoError(t, err)
	require.False(t, owner.Matched)
	req.APIKey.Group.VideoModelBillingRules = domain.VideoModelBillingRules{
		video.Endpoint: {Unit: "second", Rates: map[string]float64{"768p": .1}, SpecRates: map[string]float64{"768p-6s": .2}},
		audio.Endpoint: {Unit: "generation", Rates: map[string]float64{"auto": .3}},
	}
	req.APIKey.Group.Platform = PlatformOpenAI
	media, err := g.GroupMediaModels(ctx, req.APIKey.Group)
	require.NoError(t, err)
	require.Len(t, media, 2)
	require.Equal(t, "voice", media[1].ID)
	require.Equal(t, []string{"audio.generate"}, media[1].Capabilities.Operations)
	req.ImageURL = "https://example.com/frame.png"
	plan, release, err := s.selectAccount(ctx, req, req.Model, 1)
	require.NoError(t, err)
	release()
	require.Equal(t, 1.2, plan.amount)
	require.JSONEq(t, `{"prompt":"a lighthouse at dusk","duration":"6s","resolution":"768P","start_image_url":"https://example.com/frame.png"}`, string(plan.payload))
	req.MediaType, req.ImageURL = "audio", ""
	plan, release, err = s.selectAccount(ctx, req, "voice", 1)
	require.NoError(t, err)
	release()
	require.Equal(t, .3, plan.amount)
	require.JSONEq(t, `{"text":"a lighthouse at dusk"}`, string(plan.payload))
	_, err = falVideoResultAt(json.RawMessage(`{"images":[{"url":"a"},{"url":"b"}]}`), []string{"images", "0"})
	require.Error(t, err)
}

func TestFalSchemaImage01SubjectReference(t *testing.T) {
	const id = "fal-ai/minimax/image-01/subject-reference"
	// The public image API uses one URL. Image-01 takes it as a scalar, while
	// H3 Edit needs an array. Each contract must preserve its own wire shape.
	const doc = `{
		"paths":{
			"/fal-ai/minimax/image-01/subject-reference":{"post":{"requestBody":{"content":{"application/json":{"schema":{
				"required":["prompt","image_url"],"properties":{"prompt":{"type":"string","maxLength":1500},"image_url":{"type":"string"},
				"num_images":{"type":"integer","default":1},"aspect_ratio":{"type":"string","enum":["1:1","16:9","9:16"],"default":"1:1"}}
			}}}}}},
			"/fal-ai/minimax/image-01/subject-reference/requests/{request_id}":{"get":{"responses":{"200":{"content":{"application/json":{"schema":{
				"properties":{"images":{"type":"array","items":{"properties":{"url":{"type":"string"}}}}}
			}}}}}}}
		}
	}`
	p, err := falmodel.Infer(id, "image-to-image", json.RawMessage(doc))
	require.NoError(t, err)
	profiles := falVideoRegistry{id: compileFalProfile(p)}
	req := VideoTaskRequest{MediaType: "image", Prompt: "海浪", ImageURL: "https://example.test/ref.png", ImageSize: "1920x1080"}
	_, _, body, err := prepareFalMedia(id, req, profiles)
	require.NoError(t, err)
	require.JSONEq(t, `{"prompt":"海浪","image_url":"https://example.test/ref.png","num_images":1,"aspect_ratio":"16:9"}`, string(body))
	req.ImageSize = "1080x1920"
	_, _, _, err = prepareFalMedia(id, req, profiles)
	require.NoError(t, err)
	req.ImageSize = "1024x1536"
	_, _, _, err = prepareFalMedia(id, req, profiles)
	require.ErrorIs(t, err, ErrVideoTaskInvalid)
}

func TestFalSchemaUsageLogFitsAfterCapture(t *testing.T) {
	s, _, billing, usage, _ := falVideoFixture()
	task := videotask.Task{MediaType: "image", Model: strings.Repeat("海", 101), Endpoint: "owner/" + strings.Repeat("x", 130),
		Resolution: "landscape_16_9", QuotedBaseUSD: .1, RateMultiplier: 1, QuotedAmountUSD: .1}
	require.NoError(t, s.settle(context.Background(), task, true))
	require.Equal(t, []bool{true}, billing.settled)
	require.Len(t, usage.logs, 1)
	log := usage.logs[0]
	require.Equal(t, strings.Repeat("海", 100), log.Model)
	require.Equal(t, log.Model, log.RequestedModel)
	require.Len(t, *log.UpstreamModel, 100)
	require.Len(t, *log.UpstreamEndpoint, 128)
	require.Equal(t, ImageBillingSize2K, *log.ImageSize)
	require.Equal(t, ImageSizeSourceDefault, *log.ImageSizeSource)
	require.Equal(t, task.Resolution, *log.ImageInputSize)
	require.Nil(t, log.ImageOutputSize)
	require.Equal(t, ImageBillingSize2K, *log.BillingTier)
	for resolution, tier := range map[string]string{"auto_4K": ImageBillingSize4K, "0.5k": ImageBillingSize1K} {
		task.Resolution = resolution
		log := NewMediaTaskUsageLog(task, "")
		require.Equal(t, tier, *log.BillingTier)
		require.Equal(t, tier, *log.ImageSize)
		require.Equal(t, ImageSizeSourceInput, *log.ImageSizeSource)
		require.Equal(t, resolution, *log.ImageInputSize)
	}
}

func TestFalSchemaVideoEditSourceAndReplay(t *testing.T) {
	const endpoint = "owner/video/edit"
	p := falmodel.Profile{Endpoint: endpoint, Output: "video", PromptField: "prompt", VideoField: "video_url", ResultPath: "video"}
	req := VideoTaskRequest{Model: "editing", Prompt: "waves", VideoURL: "https://example.com/source.mp4"}
	profiles := falVideoRegistry{endpoint: compileFalProfile(p)}
	_, _, body, err := prepareFalMedia(endpoint, req, profiles)
	require.NoError(t, err)
	require.JSONEq(t, `{"prompt":"waves","video_url":"https://example.com/source.mp4"}`, string(body))
	first, err := videoTaskRequestFingerprint(req)
	require.NoError(t, err)
	req.VideoURL = "https://example.com/other.mp4"
	second, err := videoTaskRequestFingerprint(req)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	_, _, _, err = prepareFalVideo(falVideoVeo31, req)
	require.ErrorIs(t, err, ErrVideoTaskInvalid)
	req.VideoURL = ""
	_, _, _, err = prepareFalMedia(endpoint, req, profiles)
	require.ErrorIs(t, err, ErrVideoTaskInvalid)
}
