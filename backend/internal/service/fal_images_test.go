package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/falmodel"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const falTestPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="

func falImagesContext(path, contentType string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, path, nil)
	c.Request.Header.Set("Content-Type", contentType)
	return c
}

func TestFalImagesEditsNormalizeUploadsAndReplay(t *testing.T) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	require.NoError(t, w.WriteField("model", "public"))
	require.NoError(t, w.WriteField("prompt", "at sunset"))
	require.NoError(t, w.WriteField("size", "1024x1024"))
	require.NoError(t, w.WriteField("output_format", "PNG"))
	file, err := w.CreateFormFile("image[]", "a.png")
	require.NoError(t, err)
	data, err := base64.StdEncoding.DecodeString(falTestPNG)
	require.NoError(t, err)
	_, err = file.Write(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	c := falImagesContext("/images/edits", w.FormDataContentType())
	c.Request = c.Request.WithContext(WithCompositeRouteDecision(c.Request.Context(), CompositeRouteDecision{
		Matched: true, TargetPlatform: PlatformFal, PublicModel: "public", UpstreamModel: "mapped"}))
	upload, format, err := ParseFalImagesRequest(c, b.Bytes())
	require.NoError(t, err)
	require.Equal(t, "url", format)
	require.Equal(t, "public", upload.Model)
	require.Equal(t, "mapped", upload.RoutingModel)
	require.Equal(t, "/v1/images/edits", upload.InboundEndpoint)
	require.Equal(t, "data:image/png;base64,"+falTestPNG, upload.ImageInput())
	require.Empty(t, upload.ImageURL)
	jsonBody := `{"model":"public","prompt":"at sunset","size":"1024x1024","output_format":"png","response_format":"b64_json","image":"` + upload.ImageInput() + `"}`
	req, format, err := ParseFalImagesRequest(falImagesContext("/v1/images/edits", "application/json"), []byte(jsonBody))
	require.NoError(t, err)
	require.Equal(t, "b64_json", format)
	hash := func(r VideoTaskRequest) string {
		fingerprint, err := videoTaskRequestFingerprint(r)
		require.NoError(t, err)
		return fingerprint
	}
	require.Equal(t, hash(upload), hash(req))
	for _, change := range []func(*VideoTaskRequest){
		func(r *VideoTaskRequest) { r.inlineImage += "a" },
		func(r *VideoTaskRequest) { r.OutputFormat = "jpeg" },
		func(r *VideoTaskRequest) { r.ImageSize = "auto" },
		func(r *VideoTaskRequest) { r.InboundEndpoint += "/async" },
		func(r *VideoTaskRequest) { r.InboundEndpoint = "" },
	} {
		other := req
		change(&other)
		require.NotEqual(t, hash(req), hash(other))
	}
}

func TestFalImagesSingleSourceAndOptions(t *testing.T) {
	c := falImagesContext("/v1/images/edits/async", "application/json")
	for _, field := range []string{`"image_url":"https://example.org/a"`, `"images":[{"image_url":"https://example.org/a"}]`, `"image":["https://example.org/a"]`} {
		req, _, err := ParseFalImagesRequest(c, []byte(`{"model":"alias","prompt":"cat",`+field+`}`))
		require.NoError(t, err)
		require.Equal(t, "https://example.org/a", req.ImageInput())
		require.Equal(t, "/v1/images/edits/async", req.InboundEndpoint)
	}
	_, _, err := ParseFalImagesRequest(c, []byte(`{"model":"alias","prompt":"cat"}`))
	require.Error(t, err)
	c = falImagesContext("/v1/images/generations", "application/json")
	for _, field := range []string{`"n":2`, `"n":1.2`, `"stream":true`, `"mask":"https://example.org/a"`,
		`"num_images":2`, `"sync_mode":true`, `"response_format":"file"`, `"quality":"hd"`,
		`"image":"data:image/png;base64,YQ=="`, `"image":"http://example.org/a"`, `"image":"https://127.0.0.1/a"`,
		`"images":["https://example.org/a","https://example.org/b"]`, `"image_url":"https://example.org/a","image":"https://example.org/b"`} {
		_, _, err := ParseFalImagesRequest(c, []byte(`{"model":"alias","prompt":"cat",`+field+`}`))
		require.Error(t, err, field)
	}
}

// Nano Banana exposes both resolution and a size override. The quoted tier
// must be the one controlling the upstream request, including fractional tiers.
func TestFalImagesResolutionAndAspect(t *testing.T) {
	const doc = `{"paths":{
	"/app":{"post":{"requestBody":{"content":{"application/json":{"schema":{"required":["prompt"],"properties":{
		"prompt":{"type":"string","minLength":3},"image_urls":{"type":"array","items":{"type":"string"}},
		"resolution":{"type":"string","enum":["0.5K","1K","2K"],"default":"1K"},
		"aspect_ratio":{"anyOf":[{"type":"string","enum":["1:1","16:9","auto"]},{"type":"null"}],"default":"auto"},
		"image_size":{"type":"string","enum":["landscape"]},"limit_generations":{"type":"boolean"},
		"output_format":{"type":"string","enum":["png","jpeg"]},"num_images":{"type":"integer"}
	}}}}}}},
	"/app/requests/{request_id}":{"get":{"responses":{"200":{"content":{"application/json":{"schema":{"properties":{"images":{"type":"array","items":{"properties":{"url":{"type":"string"}}}}}}}}}}}}
	}}`
	p, err := falmodel.Infer("owner/app/edit", "image-to-image", json.RawMessage(doc))
	require.NoError(t, err)
	require.Empty(t, p.Options.ImageSizes)
	reg := falVideoRegistry{p.Endpoint: compileFalProfile(p)}
	req := VideoTaskRequest{MediaType: "image", Prompt: "cat", OutputFormat: "png"}
	_, _, _, err = prepareFalMedia(p.Endpoint, req, reg)
	require.ErrorIs(t, err, ErrVideoTaskInvalid)
	req.ImageURL = "https://example.org/source"
	for _, tc := range []struct{ size, tier, ratio string }{{"auto", "1K", "auto"}, {"0.5k", "0.5K", "auto"}, {"512x512", "0.5K", "1:1"}, {"2048x1152", "2K", "16:9"}} {
		req.ImageSize = tc.size
		_, input, body, err := prepareFalMedia(p.Endpoint, req, reg)
		require.NoError(t, err)
		require.Equal(t, strings.ToLower(tc.tier), input.Resolution)
		require.JSONEq(t, `{"prompt":"cat","image_urls":["https://example.org/source"],"limit_generations":true,"num_images":1,"output_format":"png","resolution":"`+tc.tier+`","aspect_ratio":"`+tc.ratio+`"}`, string(body))
	}
	for _, size := range []string{"landscape", "1024x333", "4096x4096", "unknown"} {
		req.ImageSize = size
		_, _, _, err := prepareFalMedia(p.Endpoint, req, reg)
		require.ErrorIs(t, err, ErrVideoTaskInvalid)
	}
	req.ImageSize, req.OutputFormat = "auto", "svg"
	_, _, _, err = prepareFalMedia(p.Endpoint, req, reg)
	require.ErrorIs(t, err, ErrVideoTaskInvalid)
}

func TestFalImagesPinnedDefaultAndOptionalSource(t *testing.T) {
	p := falmodel.Profile{Endpoint: "owner/art", Output: "image", ImageField: "image_url", ImageOptional: true,
		OutputFormats: []string{"PNG"}, Fixed: map[string]any{"image_size": map[string]any{"width": float64(2048), "height": float64(2048)}},
		LiteralSizes: []string{"1024x1024"}, Options: falmodel.Options{ImageSizes: []string{"auto_1.5K", "1024x1024"}}}
	for _, sizes := range [][]string{p.Options.ImageSizes, nil} {
		p.Options.ImageSizes = sizes
		profiles := falVideoRegistry{p.Endpoint: compileFalProfile(p)}
		req := VideoTaskRequest{MediaType: "image", Prompt: "sky", OutputFormat: "png", ImageSize: "auto"}
		_, input, body, err := prepareFalMedia(p.Endpoint, req, profiles)
		require.NoError(t, err)
		require.Empty(t, input.Resolution)
		require.JSONEq(t, `{"prompt":"sky","output_format":"PNG","image_size":{"width":2048,"height":2048}}`, string(body))
		// Explicit sizes need their own enabled tier, even when equal to the default.
		req.ImageSize = "2048x2048"
		_, _, _, err = prepareFalMedia(p.Endpoint, req, profiles)
		require.ErrorIs(t, err, ErrVideoTaskInvalid)
		req.ImageURL, req.ImageSize = "https://example.org/input", "auto_1.5k"
		_, input, body, err = prepareFalMedia(p.Endpoint, req, profiles)
		if len(sizes) == 0 {
			require.ErrorIs(t, err, ErrVideoTaskInvalid)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, "auto_1.5k", input.Resolution)
		require.JSONEq(t, `{"prompt":"sky","image_url":"https://example.org/input","output_format":"PNG","image_size":"auto_1.5K"}`, string(body))
		req.ImageSize = "1024x1024"
		_, _, body, err = prepareFalMedia(p.Endpoint, req, profiles)
		require.NoError(t, err)
		require.JSONEq(t, `{"prompt":"sky","image_url":"https://example.org/input","output_format":"PNG","image_size":"1024x1024"}`, string(body))
	}
}

func TestFalImagesSubmissionAndBilling(t *testing.T) {
	for _, success := range []bool{true, false} {
		ctx := context.Background()
		s, store, billing, usage, owner := falVideoFixture()
		p := falmodel.Profile{Endpoint: "owner/art", Output: "image", ResultPath: "images.0", Fixed: map[string]any{"image_size": "auto_2K"},
			Options: falmodel.Options{ImageSizes: []string{"auto_1.5K", "1536x1024"}}}
		repo := &falSchemaRepo{falVideoTestAccounts: s.accounts.(falVideoTestAccounts), saved: []falmodel.Profile{p}}
		s.accounts = repo
		repo.account.Credentials["model_mapping"] = map[string]any{"alias": p.Endpoint}
		group := owner.APIKey.Group
		group.AllowImageGeneration, group.AllowVideoGeneration = true, false
		rates := map[string]float64{"auto": .1}
		group.VideoModelBillingRules = domain.VideoModelBillingRules{p.Endpoint: {Unit: "generation", Rates: rates}}
		req, _, err := ParseFalImagesRequest(falImagesContext("/v1/images/generations", "application/json"), []byte(`{"model":"alias","prompt":"draw a dog","size":"1536x1024"}`))
		require.NoError(t, err)
		var linked []string
		req.OnTaskRecorded = func(id string) error { linked = append(linked, id); return nil }
		req.UserID, req.APIKeyID, req.GroupID, req.APIKey, req.IdempotencyKey = owner.UserID, owner.APIKeyID, owner.GroupID, owner.APIKey, owner.IdempotencyKey
		_, err = s.Submit(ctx, req)
		require.ErrorIs(t, err, ErrVideoModelPriceMissing)
		rates[req.ImageSize] = .25
		denied := errors.New("moderation denied")
		req.BeforeSubmit = func(id int64) error { require.Equal(t, repo.account.ID, id); return denied }
		_, err = s.Submit(ctx, req)
		require.ErrorIs(t, err, denied)
		require.Empty(t, billing.reserved)
		require.Empty(t, store.task.ID)
		require.Empty(t, linked)
		req.BeforeSubmit = nil
		const job = "https://queue.fal.run/owner/art/requests/job-1"
		posts := 0
		s.transport = falVideoTestTransport{do: func(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			switch r.URL.String() {
			case "https://queue.fal.run/owner/art":
				require.Equal(t, []string{store.task.ID}, linked)
				posts++
				b, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.JSONEq(t, `{"prompt":"draw a dog","image_size":{"width":1536,"height":1024}}`, string(b))
				return falVideoJSON(`{"request_id":"job-1","status_url":"` + job + `/status","response_url":"` + job + `"}`), nil
			case job + "/status":
				return falVideoJSON(`{"request_id":"job-1","status":"COMPLETED"}`), nil
			case job:
				if success {
					return falVideoJSON(`{"images":[{"url":"https://v3.fal.media/dog.png","width":1536,"height":1024}]}`), nil
				}
				return falVideoJSON(`{"images":[{"url":"https://other.test/dog.png"}]}`), nil
			}
			return nil, errors.New("unexpected request")
		}}
		task, err := s.Submit(ctx, req)
		require.NoError(t, err)
		require.Equal(t, .25, task.QuotedAmountUSD)
		require.Equal(t, req.ImageSize, task.Resolution)
		delete(rates, req.ImageSize)
		_, err = s.Submit(ctx, req)
		require.NoError(t, err)
		req.ImageSize = "auto"
		_, err = s.Submit(ctx, req)
		require.ErrorIs(t, err, ErrVideoTaskConflict)
		require.Equal(t, []string{task.ID, task.ID}, linked, "only the creator and the exact replay may receive the durable ID")
		require.NoError(t, advanceFalVideoFixture(ctx, t, s, store))
		require.NoError(t, advanceFalVideoFixture(ctx, t, s, store))
		require.Equal(t, 1, posts)
		require.Len(t, billing.reserved, 1)
		require.Equal(t, []bool{success}, billing.settled)
		if success {
			require.Equal(t, "succeeded", store.task.State)
			require.Len(t, usage.logs, 1)
			require.Equal(t, "/v1/images/generations", *usage.logs[0].InboundEndpoint)
			require.Equal(t, "1536x1024", *usage.logs[0].BillingTier)
			require.Equal(t, .25, usage.logs[0].ActualCost)
		} else {
			require.Equal(t, "failed", store.task.State)
			require.Empty(t, usage.logs)
		}
	}
}

func TestFalImagesLinkFailureBeforeReservation(t *testing.T) {
	ctx := context.Background()
	s, store, billing, usage, req := falVideoFixture()
	p := falmodel.Profile{Endpoint: "owner/art", Output: "image", ResultPath: "images.0"}
	repo := &falSchemaRepo{falVideoTestAccounts: s.accounts.(falVideoTestAccounts), saved: []falmodel.Profile{p}}
	s.accounts = repo
	repo.account.Credentials["model_mapping"] = map[string]any{req.Model: p.Endpoint}
	req.MediaType, req.InboundEndpoint = "image", "/v1/images/generations/async"
	req.APIKey.Group.AllowImageGeneration = true
	req.APIKey.Group.VideoModelBillingRules = domain.VideoModelBillingRules{p.Endpoint: {Unit: "generation", Rates: map[string]float64{"auto": .25}}}
	req.OnTaskRecorded = func(string) error { return ErrImageTaskUnavailable }
	_, err := s.Submit(ctx, req)
	require.ErrorIs(t, err, ErrVideoTaskTemporarilyUnavailable)
	require.Empty(t, billing.reserved)
	require.Equal(t, "image_task_link_failed", store.task.ErrorCode)
	require.NoError(t, advanceFalVideoFixture(ctx, t, s, store))
	require.Equal(t, "failed", store.task.State)
	require.Empty(t, usage.logs)
	// A replay with broken storage must leave the original task untouched.
	store.task.State = "queued"
	_, err = s.Submit(ctx, req)
	require.ErrorIs(t, err, ErrVideoTaskTemporarilyUnavailable)
	require.Equal(t, "queued", store.task.State)
}

type falImageRoutingRepo struct {
	*falSchemaRepo
	other []Account
}

func (r *falImageRoutingRepo) ListModelAvailabilityCandidates(_ context.Context, _ *int64, platforms []string, _ bool) ([]Account, error) {
	var accounts []Account
	if slices.Contains(platforms, PlatformFal) {
		accounts = append(accounts, *r.account)
	}
	for _, a := range r.other {
		if slices.Contains(platforms, a.Platform) {
			accounts = append(accounts, a)
		}
	}
	return accounts, nil
}

func TestFalImagesOwnershipAndExplicitRoute(t *testing.T) {
	ctx := context.Background()
	s, _, _, _, req := falVideoFixture()
	p := falmodel.Profile{Endpoint: "owner/app", Output: "image", ResultPath: "images.0"}
	r := &falImageRoutingRepo{falSchemaRepo: &falSchemaRepo{falVideoTestAccounts: s.accounts.(falVideoTestAccounts), saved: []falmodel.Profile{p}}}
	const model = "gpt-image-1"
	r.account.Credentials["model_mapping"] = map[string]any{model: p.Endpoint, "other-*": p.Endpoint, "movie": falVideoUpstreamModel}
	g := &GatewayService{accountRepo: r}
	resolver := NewCompositeRouteResolver(nil)
	resolver.falImageResolver = g.resolveFalImageOwnership
	for _, name := range []string{"other-alias", "movie", p.Endpoint} {
		d, err := resolver.ResolveFalImageMapping(ctx, req.GroupID, name)
		require.NoError(t, err)
		require.False(t, d.Matched)
	}
	r.other = []Account{{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"model_mapping": map[string]any{"gpt-*": model}}}}
	d, err := resolver.Resolve(ctx, req.GroupID, model, CompositeRouteEndpointImages)
	require.NoError(t, err)
	require.Equal(t, PlatformFal, d.TargetPlatform)
	r.other[0].Credentials["model_mapping"] = map[string]any{model: model}
	d, err = resolver.Resolve(ctx, req.GroupID, model, CompositeRouteEndpointImages)
	require.NoError(t, err)
	require.Equal(t, CompositeRouteReasonAmbiguous, d.Reason)
	for _, tc := range []struct {
		platform, subscription   string
		oauth, matched, conflict bool
	}{
		{PlatformOpenAI, "", false, false, true},
		{PlatformGrok, "", false, true, false}, // OpenAI is outside the group's native platform.
		{PlatformOpenAI, "", true, false, false},
		{PlatformComposite, "", true, false, false},
		{PlatformGrok, SubscriptionTypeSubscription, false, false, false},
	} {
		group := &Group{ID: req.GroupID, Platform: tc.platform, Hydrated: true, Status: StatusActive, AllowImageGeneration: true,
			RequireOAuthOnly: tc.oauth, SubscriptionType: tc.subscription}
		mapped, err := resolver.ResolveFalImageMapping(g.withGroupContext(ctx, group), group.ID, model)
		require.NoError(t, err)
		require.Equal(t, tc.matched, mapped.Matched)
		require.Equal(t, tc.conflict, mapped.Reason == CompositeRouteReasonAmbiguous)
	}
	resolver.repo = compositeRouteRepoStub{routes: []CompositeModelRoute{
		{GroupID: req.GroupID, PublicModel: model, Endpoint: CompositeRouteEndpointImages, MatchType: CompositeRouteMatchExact, TargetPlatform: PlatformOpenAI, Enabled: true},
		{GroupID: req.GroupID, PublicModel: "art", UpstreamModel: model, Endpoint: CompositeRouteEndpointImages, MatchType: CompositeRouteMatchExact, TargetPlatform: PlatformFal, Enabled: true},
		{GroupID: req.GroupID, PublicModel: "art", Endpoint: CompositeRouteEndpointAny, TargetPlatform: PlatformFal, Enabled: true},
	}}
	d, err = resolver.Resolve(ctx, req.GroupID, model, CompositeRouteEndpointImages)
	require.NoError(t, err)
	require.Equal(t, PlatformOpenAI, d.TargetPlatform)
	d, err = resolver.Resolve(ctx, req.GroupID, "art", CompositeRouteEndpointImages)
	require.NoError(t, err)
	require.Equal(t, PlatformFal, d.TargetPlatform)
	require.Equal(t, model, d.UpstreamModel)
	d, err = resolver.Resolve(ctx, req.GroupID, "art", CompositeRouteEndpointResponses)
	require.NoError(t, err)
	require.NotEqual(t, PlatformFal, d.TargetPlatform)
	g.compositeResolver = resolver
	group := req.APIKey.Group
	group.Platform, group.AllowImageGeneration, group.AllowVideoGeneration = PlatformComposite, true, false
	models, err := g.GroupModels(ctx, group, group.Platform)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(models, func(m ModelCatalogEntry) bool {
		return m.ID == "art" && slices.Contains(m.Capabilities.Operations, "image.generate")
	}))
}
