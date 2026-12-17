package service

import (
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestFalMiniMaxRequestedSpecsAndQuotes(t *testing.T) {
	const image = "https://example.test/frame.png"
	catalog := make(map[string]VideoBillingModel)
	for _, model := range VideoBillingCatalog() {
		catalog[model.ID] = model
	}
	for _, tc := range []struct {
		endpoint string
		request  VideoTaskRequest
		payload  string
		cost     float64
	}{
		{"fal-ai/minimax/hailuo-02/standard/image-to-video", VideoTaskRequest{ImageURL: image, Resolution: "512p", Duration: 10},
			`{"prompt":"海浪","image_url":"` + image + `","duration":"10","resolution":"512P"}`, .17},
		{"fal-ai/minimax/hailuo-2.3/standard/text-to-video", VideoTaskRequest{Resolution: "768p", Duration: 10},
			`{"prompt":"海浪","duration":"10"}`, .56},
		{"fal-ai/minimax/hailuo-2.3-fast/standard/image-to-video", VideoTaskRequest{ImageURL: image, Duration: 10},
			`{"prompt":"海浪","image_url":"` + image + `","duration":"10"}`, .32},
		{"minimax/h3/text-to-video", VideoTaskRequest{Resolution: "4k", Duration: 15, AspectRatio: "21:9"},
			`{"prompt":"海浪","resolution":"4K","duration":15,"aspect_ratio":"21:9","sync_mode":false,"prompt_expansion_mode":"balanced"}`, 2.4},
		{"minimax/h3-max/image-to-video", VideoTaskRequest{ImageURL: image, Resolution: "1080p", Duration: 1},
			`{"prompt":"海浪","image_url":"` + image + `","resolution":"1080P","duration":1,"sync_mode":false,"prompt_expansion_mode":"balanced"}`, .16},
		{"minimax/h3-max-turbo/image-to-video", VideoTaskRequest{ImageURL: image, Resolution: "480p", Duration: 8},
			`{"prompt":"海浪","image_url":"` + image + `","resolution":"480P","duration":8,"sync_mode":false,"prompt_expansion_mode":"balanced"}`, .2},
		{"minimax/h3-max-turbo/reference-to-video", VideoTaskRequest{ImageURL: image, Resolution: "480p", Duration: 8, AspectRatio: "9:16"},
			`{"prompt":"海浪","reference_image_urls":["` + image + `"],"resolution":"480P","duration":8,"aspect_ratio":"9:16","sync_mode":false,"prompt_expansion_mode":"balanced"}`, .4},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			tc.request.Prompt = "海浪"
			profile, input, body, err := prepareFalVideo(tc.endpoint, tc.request)
			require.NoError(t, err)
			require.JSONEq(t, tc.payload, string(body))
			r := catalog[tc.endpoint].Recommendation
			require.NotNil(t, r)
			group := &Group{VideoModelBillingRules: domain.VideoModelBillingRules{tc.endpoint: r.VideoModelBillingRule}}
			amount, err := quoteFalVideo(group, profile, input, 1)
			require.NoError(t, err)
			require.Equal(t, tc.cost, amount)
		})
	}
}

func TestFalMiniMaxLegacyPricesKeepExactTiers(t *testing.T) {
	const h3 = "minimax/h3/text-to-video"
	const hailuo = "fal-ai/minimax/hailuo-02/standard/image-to-video"
	prices := NormalizeVideoModelPrices(map[string]map[string]float64{
		h3:                               {"480p": .01, "768P": .02, "2K": .03, "512p": .04},
		hailuo:                           {"512P": .05},
		VideoPriceFamilyGrokImagineVideo: {"768p": .06, "2k": .07},
	})
	require.Equal(t, map[string]float64{"480p": .01, "768p": .02, "2k": .03}, prices[h3])
	require.Equal(t, map[string]float64{"512p": .05}, prices[hailuo])
	require.NotContains(t, prices, VideoPriceFamilyGrokImagineVideo)
	require.Nil(t, LookupVideoModelPrice(prices, h3, "512p"))
	require.Equal(t, testVideoPrice(.03), LookupVideoModelPrice(prices, h3, "2k"))
	profile, input, _, err := prepareFalVideo(h3, VideoTaskRequest{Prompt: "waves"})
	require.NoError(t, err)
	amount, err := quoteFalVideo(&Group{VideoModelPrices: prices}, profile, input, 1)
	require.NoError(t, err)
	require.Equal(t, .15, amount)
}

func TestFalMiniMaxCatalog(t *testing.T) {
	const text = "fal-ai/minimax/hailuo-2.3/standard/text-to-video"
	const ref = "minimax/h3-max/reference-to-video"
	got := projectFalModelCatalog(&UpstreamModelCatalog{Capabilities: []UpstreamModelCapability{
		{ID: text, Status: "active", Reason: "not_adapted"},
		{ID: ref, Status: "active", Reason: "not_adapted"},
		{ID: "minimax/h3/text-to-video/lora", Status: "active"},
		{ID: "minimax/h3-max/lip-sync/image-to-video", Status: "active"},
		{ID: "fal-ai/minimax/hailuo-2.3-fast/pro/text-to-video", Status: "active"},
	}})
	require.Equal(t, []string{text, ref}, got.Models)
	require.Equal(t, []string{"text"}, got.Capabilities[0].InputModalities)
	require.Equal(t, []string{"text", "image"}, got.Capabilities[1].InputModalities)
	require.True(t, got.Capabilities[1].RequiresPrice)
}

func TestFalMiniMaxPromptLimitCountsCharacters(t *testing.T) {
	const text = "fal-ai/minimax/hailuo-2.3/standard/text-to-video"
	req := VideoTaskRequest{Prompt: strings.Repeat("海", 2000)}
	_, _, _, err := prepareFalVideo(text, req)
	require.NoError(t, err)
	req.Prompt += "浪"
	_, _, _, err = prepareFalVideo(text, req)
	require.ErrorIs(t, err, ErrVideoTaskInvalid)
}
