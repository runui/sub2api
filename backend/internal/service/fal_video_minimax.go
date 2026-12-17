package service

import "strings"

// MiniMax uses uppercase resolution enums on the wire. Keep the public input,
// saved task and group price keys in the gateway's lowercase convention.
func encodeMiniMaxResolution(body map[string]any, spec falVideoSpec) {
	body["resolution"] = strings.ToUpper(spec.Resolution)
}

func (profiles falVideoRegistry) registerMiniMax() {
	// Video-01 uses the base ID for text. Its output and the Hailuo Pro output
	// are fixed by the endpoint, so neither duration nor resolution goes to fal.
	video01 := falVideoProfile{Version: "video01-v1", MaxPromptChars: 2000, SpecPricing: true,
		Durations: []int{6}, DefaultDuration: 6, Resolutions: []string{"720p"}, DefaultResolution: "720p"}
	video01Image := video01
	video01Image.ImageField = "image_url"
	for _, base := range []string{"fal-ai/minimax/video-01", "fal-ai/minimax/video-01-live", "fal-ai/minimax/video-01-director"} {
		profiles.add(base, video01)
		profiles.add(base+"/image-to-video", video01Image)
	}
	video01Image.ImageField = "subject_reference_image_url"
	profiles.add("fal-ai/minimax/video-01-subject-reference", video01Image)

	pro := falVideoProfile{Version: "hailuo02-v1", MaxPromptChars: 2000, Durations: []int{6}, DefaultDuration: 6,
		Resolutions: []string{"1080p"}, DefaultResolution: "1080p"}
	profiles.pair("fal-ai/minimax/hailuo-02/pro", pro, pro, "image_url")
	standard := falVideoProfile{Version: "hailuo02-standard-v1", MaxPromptChars: 2000,
		DurationEncoding: "string", Durations: []int{6, 10}, DefaultDuration: 6,
		Resolutions: []string{"768p"}, DefaultResolution: "768p"}
	// Only the 02 Standard image endpoint exposes a choice of resolutions.
	image02 := standard
	image02.Resolutions, image02.EncodeSpec = []string{"512p", "768p"}, encodeMiniMaxResolution
	profiles.pair("fal-ai/minimax/hailuo-02/standard", standard, image02, "image_url")
	fast02 := standard
	fast02.Version = "hailuo02-fast-v1"
	fast02.ImageField, fast02.Resolutions, fast02.DefaultResolution = "image_url", []string{"512p"}, "512p"
	profiles.add("fal-ai/minimax/hailuo-02-fast/image-to-video", fast02)

	// Hailuo 2.3 charges per clip, with separate 6s and 10s Standard prices.
	standard.Version, standard.SpecPricing = "hailuo23-standard-v1", true
	pro.Version, pro.SpecPricing = "hailuo23-pro-v1", true
	profiles.pair("fal-ai/minimax/hailuo-2.3/standard", standard, standard, "image_url")
	profiles.pair("fal-ai/minimax/hailuo-2.3/pro", pro, pro, "image_url")
	standard.ImageField, pro.ImageField = "image_url", "image_url"
	profiles.add("fal-ai/minimax/hailuo-2.3-fast/standard/image-to-video", standard)
	profiles.add("fal-ai/minimax/hailuo-2.3-fast/pro/image-to-video", pro)

	h3 := falVideoProfile{Version: "h3-v1", DurationEncoding: "integer", DefaultDuration: 5,
		Durations:   []int{5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
		Resolutions: []string{"480p", "768p", "2k", "4k"}, DefaultResolution: "2k", EncodeSpec: encodeMiniMaxResolution,
		FixedFields: map[string]any{"sync_mode": false, "prompt_expansion_mode": "balanced"}}
	profiles.addMiniMaxH3("minimax/h3", "fal-ai/minimax_h3", h3)
	// Max accepts fractional durations from 0.92s. The public API uses whole seconds.
	h3.Version, h3.Durations = "h3-max-v1", []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	h3.Resolutions, h3.DefaultResolution = []string{"480p", "768p", "1080p"}, "768p"
	profiles.addMiniMaxH3("minimax/h3-max", "fal-ai/minimax-h3-turbo", h3)
	profiles.addMiniMaxH3("minimax/h3-max-turbo", "fal-ai/minimax-h3-turbo/max-turbo", h3)
}

func (profiles falVideoRegistry) addMiniMaxH3(base, deployment string, image falVideoProfile) {
	// First-frame generation follows the input canvas. Text and subject
	// reference generation each have their own aspect ratio defaults.
	text := image
	text.SendAspect, text.DefaultAspectRatio = true, "16:9"
	text.AspectRatios = []string{"21:9", "16:9", "4:3", "1:1", "3:4", "9:16"}
	// fal exposes these models under public aliases. Match Queue references
	// against the per-operation deployment IDs from the official OpenAPI.
	text.Deployment, image.Deployment = deployment+"/text-to-video", deployment+"/image-to-video"
	profiles.pair(base, text, image, "image_url")
	reference := text
	reference.Deployment = deployment + "/reference-to-video"
	reference.ImageField, reference.ImageAsArray = "reference_image_urls", true
	reference.DefaultAspectRatio = "adaptive"
	reference.AspectRatios = append([]string{"adaptive"}, text.AspectRatios...)
	profiles.add(base+"/reference-to-video", reference)
}
