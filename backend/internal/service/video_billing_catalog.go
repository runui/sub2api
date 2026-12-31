package service

import (
	"context"
	"sort"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/domain"
)

type VideoBillingModel struct {
	Output            string                      `json:"output,omitempty"`
	PerGenerationOnly bool                        `json:"per_generation_only,omitempty"`
	ID                string                      `json:"id"`
	Name              string                      `json:"name"`
	Aliases           []string                    `json:"aliases,omitempty"`
	Resolutions       []string                    `json:"resolutions"`
	Specs             []VideoPriceOption          `json:"specs,omitempty"`
	AllowZeroRate     bool                        `json:"allow_zero_rate"`
	Recommendation    *VideoBillingRecommendation `json:"recommendation,omitempty"`
}

type VideoPriceOption struct {
	Key         string `json:"key"`
	Resolution  string `json:"resolution"`
	Duration    int    `json:"duration"`
	AspectRatio string `json:"aspect_ratio,omitempty"`
}

type VideoBillingRecommendation struct {
	domain.VideoModelBillingRule
	Source     string `json:"source"`
	CheckedOn  string `json:"checked_on"`
	Conditions string `json:"conditions,omitempty"`
	Estimated  bool   `json:"estimated,omitempty"`
}

func VideoBillingCatalog() []VideoBillingModel {
	return mediaBillingCatalog(nil)
}

func (s *adminServiceImpl) GetVideoPricingCatalog(ctx context.Context) ([]VideoBillingModel, error) {
	profiles, err := loadFalProfiles(ctx, s.accountRepo, nil)
	if err != nil {
		return nil, err
	}
	return mediaBillingCatalog(profiles), nil
}

func mediaBillingCatalog(profiles falVideoRegistry) []VideoBillingModel {
	rows := []VideoBillingModel{
		{ID: VideoPriceFamilyGrokImagineVideo, Name: "Grok Imagine Video", Resolutions: falImagineVideoResolutions, AllowZeroRate: true,
			Recommendation: &VideoBillingRecommendation{VideoModelBillingRule: domain.VideoModelBillingRule{Unit: domain.VideoBillingPerSecond, Rates: map[string]float64{"480p": .05, "720p": .07}}, Source: "https://docs.x.ai/developers/models/grok-imagine-video", CheckedOn: "2026-11-25", Conditions: "xai_output_only"}},
		{ID: VideoPriceFamilyGrokImagineVideo15, Name: "Grok Imagine Video 1.5", Aliases: []string{falVideoUpstreamModel, falVideoTextEndpoint, falVideoImageEndpoint}, Resolutions: falImagineVideoResolutions, AllowZeroRate: true,
			Recommendation: &VideoBillingRecommendation{VideoModelBillingRule: domain.VideoModelBillingRule{Unit: domain.VideoBillingPerSecond, Rates: map[string]float64{"480p": .08, "720p": .14, "1080p": .25}}, Source: "https://fal.ai/models/" + falVideoImageEndpoint + "/llms.txt", CheckedOn: "2026-11-25", Conditions: "output_only"}},
	}
	add := func(id string, p falVideoProfile) {
		row := VideoBillingModel{ID: id, Name: strings.TrimPrefix(id, "fal-ai/"), Output: p.Output, PerGenerationOnly: p.DefaultDuration == 0}
		for _, resolution := range p.Resolutions {
			row.Resolutions = append(row.Resolutions, falVideoResolutionPriceKey(resolution))
		}
		for _, spec := range p.specs() {
			if key := p.specKey(spec); key != "" {
				row.Specs = append(row.Specs, VideoPriceOption{key, falVideoResolutionPriceKey(spec.Resolution), spec.Duration, spec.AspectRatio})
			}
		}
		// An imported variant must never inherit a similarly named model's price.
		if p.Output == "" {
			row.Recommendation = recommendVideoRate(row)
		}
		rows = append(rows, row)
	}
	for id, p := range falVideoProfiles {
		add(id, p)
	}
	for id, p := range profiles {
		if p.Output != "image" {
			add(id, p)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows
}

// These are official cost references for our pinned request options, not
// retail defaults. Missing or ambiguous upstream prices are intentionally absent.
func recommendVideoRate(model VideoBillingModel) *VideoBillingRecommendation {
	id := model.ID
	r := &VideoBillingRecommendation{VideoModelBillingRule: domain.VideoModelBillingRule{Unit: domain.VideoBillingPerSecond}, Source: "https://fal.ai/models/" + id + "/llms.txt", CheckedOn: "2026-11-25"}
	switch {
	case strings.HasPrefix(id, "fal-ai/veo3.1/fast"):
		r.Rates, r.Conditions = map[string]float64{"720p": .10, "1080p": .10, "4k": .30}, "audio_off"
	case strings.HasPrefix(id, "fal-ai/veo3.1"):
		r.Rates, r.Conditions = map[string]float64{"720p": .20, "1080p": .20, "4k": .40}, "audio_off"
	case id == "wan/v2.6/image-to-video/flash":
		r.Rates, r.Conditions = map[string]float64{"720p": .05, "1080p": .075}, "audio_off"
	case strings.HasPrefix(id, "wan/v2.6/"):
		r.Rates = map[string]float64{"720p": .10, "1080p": .15}
	case strings.HasPrefix(id, "fal-ai/kling-video/v3/standard/"):
		r.Rates, r.Conditions = map[string]float64{"auto": .084}, "audio_off"
	case strings.HasPrefix(id, "fal-ai/kling-video/v3/pro/"):
		r.Rates, r.Conditions = map[string]float64{"auto": .112}, "audio_off"
	case strings.HasPrefix(id, "fal-ai/kling-video/v2.6/pro/"):
		r.Rates, r.Conditions = map[string]float64{"auto": .07}, "audio_off"
	case strings.HasPrefix(id, "fal-ai/minimax/"), strings.HasPrefix(id, "minimax/"):
		return recommendMiniMaxVideoRate(id, r)
	case strings.HasPrefix(id, "fal-ai/pixverse/v5.5/"):
		r.Unit, r.Conditions = domain.VideoBillingPerGeneration, "single_clip_audio_off"
		r.SpecRates = make(map[string]float64)
		base := map[string]int{"360p": 15, "540p": 15, "720p": 20, "1080p": 40}
		factor := map[int]int{5: 10, 8: 20, 10: 22}
		for _, spec := range model.Specs {
			r.SpecRates[spec.Key] = float64(base[spec.Resolution]*factor[spec.Duration]) / 1000
		}
	case strings.HasPrefix(id, "bytedance/seedance-2.0/"):
		// The published 720p rates are examples of pixel-dependent token pricing.
		// Offer the estimate only for our pinned 5s/16:9 request, not all 720p output.
		r.Unit, r.Estimated = domain.VideoBillingPerGeneration, true
		price := 1.517
		if strings.HasPrefix(id, "bytedance/seedance-2.0/fast/") {
			price = 1.2095
		}
		r.SpecRates = map[string]float64{"720p-5s-16x9": price}
	case strings.HasPrefix(id, "fal-ai/ltx-2.3-quality/"):
		// The official 1280x720/121-frame example matches our pinned payload.
		r.Unit, r.Estimated = domain.VideoBillingPerGeneration, true
		r.SpecRates = map[string]float64{"720p-5s-16x9": .270}
	default:
		return nil
	}
	return r
}

func recommendMiniMaxVideoRate(id string, r *VideoBillingRecommendation) *VideoBillingRecommendation {
	r.CheckedOn = "2026-12-17"
	switch id {
	case "minimax/h3/text-to-video", "minimax/h3/image-to-video", "minimax/h3/reference-to-video":
		r.Rates = map[string]float64{"480p": .05, "768p": .06, "2k": .13, "4k": .16}
	case "minimax/h3-max-turbo/text-to-video", "minimax/h3-max-turbo/image-to-video":
		r.Rates = map[string]float64{"480p": .025, "768p": .04, "1080p": .08}
	case "minimax/h3-max/text-to-video", "minimax/h3-max/image-to-video",
		"minimax/h3-max/reference-to-video", "minimax/h3-max-turbo/reference-to-video":
		// Turbo reference uses the Max rate. One reference image fits within
		// the included 4096 tokens, even at the largest accepted aspect ratio.
		r.Rates = map[string]float64{"480p": .05, "768p": .08, "1080p": .16}
	case "fal-ai/minimax/hailuo-02/pro/text-to-video", "fal-ai/minimax/hailuo-02/pro/image-to-video":
		r.Rates = map[string]float64{"1080p": .08}
	case "fal-ai/minimax/hailuo-02/standard/text-to-video":
		r.Rates = map[string]float64{"768p": .045}
	case "fal-ai/minimax/hailuo-02/standard/image-to-video":
		r.Rates, r.Estimated = map[string]float64{"512p": .017, "768p": .045}, true
	case "fal-ai/minimax/hailuo-02-fast/image-to-video":
		r.Rates, r.Estimated = map[string]float64{"512p": .017}, true
	case "fal-ai/minimax/hailuo-2.3/standard/text-to-video", "fal-ai/minimax/hailuo-2.3/standard/image-to-video":
		r.Unit, r.SpecRates = domain.VideoBillingPerGeneration, map[string]float64{"768p-6s": .28, "768p-10s": .56}
	case "fal-ai/minimax/hailuo-2.3-fast/standard/image-to-video":
		r.Unit, r.SpecRates = domain.VideoBillingPerGeneration, map[string]float64{"768p-6s": .19, "768p-10s": .32}
	case "fal-ai/minimax/hailuo-2.3/pro/text-to-video", "fal-ai/minimax/hailuo-2.3/pro/image-to-video":
		r.Unit, r.SpecRates = domain.VideoBillingPerGeneration, map[string]float64{"1080p-6s": .49}
	case "fal-ai/minimax/hailuo-2.3-fast/pro/image-to-video":
		r.Unit, r.SpecRates = domain.VideoBillingPerGeneration, map[string]float64{"1080p-6s": .33}
	case "fal-ai/minimax/video-01", "fal-ai/minimax/video-01/image-to-video", "fal-ai/minimax/video-01-subject-reference",
		"fal-ai/minimax/video-01-live", "fal-ai/minimax/video-01-live/image-to-video",
		"fal-ai/minimax/video-01-director", "fal-ai/minimax/video-01-director/image-to-video":
		r.Unit, r.SpecRates = domain.VideoBillingPerGeneration, map[string]float64{"720p-6s": .5}
	default:
		return nil
	}
	return r
}
