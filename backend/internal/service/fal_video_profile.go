package service

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/falmodel"
	"github.com/Wei-Shaw/sub2api/internal/pkg/falvideo"
)

const (
	falVideoVeo31            = "fal-ai/veo3.1"
	falVideoVeo31Fast        = "fal-ai/veo3.1/fast"
	falVideoImagine15Version = "imagine15-v1"
)

type falVideoProfile struct {
	Output, PromptField, VideoField string
	MinPromptChars                  int
	Endpoint, Version, ImageField   string
	Deployment                      string
	ImageAsArray                    bool
	ImageOptional                   bool
	ImageSize                       *falmodel.ImageSize
	OutputFormats                   []string
	Durations                       []int
	DefaultDuration                 int
	DurationEncoding                string
	Resolutions, AspectRatios       []string
	DefaultResolution               string
	DefaultAspectRatio              string
	MaxPromptChars                  int
	SendResolution, SendAspect      bool
	FixedFields                     map[string]any
	SpecPricing                     bool
	ExcludedSpecs                   []falVideoSpec
	MaxPromptBytes                  int
	EncodeSpec                      func(map[string]any, falVideoSpec)
	ResultPath                      []string
}

var falImagineVideoResolutions = []string{"480p", "720p", "1080p"}

// Reviewed built-ins take precedence over imported Queue schemas.
var falVideoProfiles = func() falVideoRegistry {
	profiles := make(falVideoRegistry)
	for _, base := range []string{falVideoVeo31, falVideoVeo31Fast} {
		profile := falVideoProfile{
			Endpoint: base, Version: "veo31-v1", Durations: []int{4, 6, 8}, DefaultDuration: 8, DurationEncoding: "seconds_suffix",
			Resolutions: []string{"720p", "1080p", "4k"}, DefaultResolution: "720p",
			AspectRatios: []string{"16:9", "9:16"}, DefaultAspectRatio: "16:9", MaxPromptChars: 20000, ResultPath: []string{"video"},
			SendResolution: true, SendAspect: true, FixedFields: map[string]any{"generate_audio": false},
		}
		profiles[base] = profile
		profile.Endpoint, profile.ImageField = base+"/image-to-video", "image_url"
		profile.AspectRatios = []string{"auto", "16:9", "9:16"}
		profile.DefaultAspectRatio = "auto"
		profiles[profile.Endpoint] = profile
	}
	registerFalVideoProfiles(profiles)
	return profiles
}()

func falVideoRegisteredModel(model string) bool {
	_, exists := falVideoProfiles[model]
	return exists || model == falVideoUpstreamModel
}

func prepareFalVideo(model string, req VideoTaskRequest) (falVideoProfile, falvideo.Input, json.RawMessage, error) {
	return prepareFalMedia(model, req, nil)
}

func prepareFalMedia(model string, req VideoTaskRequest, profiles falVideoRegistry) (falVideoProfile, falvideo.Input, json.RawMessage, error) {
	// Preserve the older global byte ceiling for reviewed video endpoints.
	if falVideoRegisteredModel(model) && len(req.Prompt) > 32<<10 {
		return falVideoProfile{}, falvideo.Input{}, nil, ErrVideoTaskInvalid
	}
	if model == falVideoUpstreamModel {
		if req.VideoURL != "" || req.output() != "video" {
			return falVideoProfile{}, falvideo.Input{}, nil, ErrVideoTaskInvalid
		}
		input, err := falVideoInput(req)
		endpoint := falVideoTextEndpoint
		if input.ImageURL != "" {
			endpoint = falVideoImageEndpoint
		}
		profile := falVideoProfile{Endpoint: endpoint, Version: falVideoImagine15Version, ResultPath: []string{"video"}}
		if err != nil {
			return profile, input, nil, err
		}
		body, err := json.Marshal(input)
		return profile, input, body, err
	}
	profile, ok := falVideoProfiles[model]
	if !ok {
		profile, ok = profiles[model]
	}
	if !ok || firstNonEmpty(profile.Output, "video") != req.output() {
		return profile, falvideo.Input{}, nil, ErrVideoTaskNotFound
	}
	canonical, err := validateVideoTaskInput(req)
	input := falvideo.Input(canonical)
	if err != nil {
		return profile, input, nil, err
	}
	if (profile.ImageField == "" && input.ImageURL != "") || (profile.ImageField != "" && !profile.ImageOptional && input.ImageURL == "") || (profile.VideoField != "") != (req.VideoURL != "") {
		return profile, input, nil, fmt.Errorf("%w: media input does not match this model", ErrVideoTaskInvalid)
	}
	if chars := utf8.RuneCountInString(input.Prompt); chars < profile.MinPromptChars || profile.MaxPromptChars > 0 && chars > profile.MaxPromptChars {
		return profile, input, nil, fmt.Errorf("%w: unsupported prompt length for this model", ErrVideoTaskInvalid)
	}
	if profile.MaxPromptBytes > 0 && len(input.Prompt) > profile.MaxPromptBytes {
		return profile, input, nil, fmt.Errorf("%w: prompt is too long for this model", ErrVideoTaskInvalid)
	}
	if input.Duration == 0 {
		input.Duration = profile.DefaultDuration
	}
	if !slices.Contains(profile.Durations, input.Duration) {
		return profile, input, nil, fmt.Errorf("%w: duration must be one of %v", ErrVideoTaskInvalid, profile.Durations)
	}
	var imageSize any
	if profile.Output == "image" {
		input.Resolution = strings.ToLower(input.Resolution)
		imageSize, err = profile.resolveImageSize(req.ImageSize, &input)
		if err != nil {
			return profile, input, nil, err
		}
	}
	// Only send fields the endpoint understands; defaults that change the cost
	// (such as optional audio) are pinned by its contract, not by the client.
	payload := map[string]any{firstNonEmpty(profile.PromptField, "prompt"): input.Prompt}
	if profile.VideoField != "" {
		payload[profile.VideoField] = req.VideoURL
	}
	for key, value := range profile.FixedFields {
		payload[key] = value
	}
	if imageSize != nil {
		payload["image_size"] = imageSize
	} else if err := profile.encodeOutputSpec(&input, payload); err != nil {
		return profile, input, nil, err
	}
	if req.OutputFormat != "" {
		// Standard Images normalizes case, but fal enums are case sensitive.
		i := slices.IndexFunc(profile.OutputFormats, func(v string) bool { return strings.EqualFold(v, req.OutputFormat) })
		if i < 0 {
			return profile, input, nil, fmt.Errorf("%w: unsupported output_format", ErrVideoTaskInvalid)
		}
		payload["output_format"] = profile.OutputFormats[i]
	}
	switch profile.DurationEncoding {
	case "seconds_suffix":
		payload["duration"] = strconv.Itoa(input.Duration) + "s"
	case "string":
		payload["duration"] = strconv.Itoa(input.Duration)
	case "integer":
		payload["duration"] = input.Duration
	}
	if profile.ImageField != "" && input.ImageURL != "" {
		// Reference endpoints accept a list. The gateway validates and bills one image.
		if profile.ImageAsArray {
			payload[profile.ImageField] = []string{input.ImageURL}
		} else {
			payload[profile.ImageField] = input.ImageURL
		}
	}
	body, err := json.Marshal(payload)
	return profile, input, body, err
}

// Apply defaults only when the model's resolution/aspect selector is in use.
func (p falVideoProfile) encodeOutputSpec(input *falvideo.Input, payload map[string]any) error {
	if input.Resolution == "" {
		input.Resolution = p.DefaultResolution
	}
	if input.Resolution != "" && len(p.Resolutions) == 1 && p.Resolutions[0] == "" {
		return fmt.Errorf("%w: omit resolution; this endpoint chooses the output size", ErrVideoTaskInvalid)
	}
	if !slices.Contains(p.Resolutions, input.Resolution) {
		return fmt.Errorf("%w: resolution must be one of %v", ErrVideoTaskInvalid, p.Resolutions)
	}
	if input.AspectRatio == "" {
		input.AspectRatio = p.DefaultAspectRatio
	}
	if (input.AspectRatio != "" || len(p.AspectRatios) != 0) && !slices.Contains(p.AspectRatios, input.AspectRatio) {
		return fmt.Errorf("%w: unsupported aspect_ratio", ErrVideoTaskInvalid)
	}
	spec := falVideoSpecFromInput(*input)
	if !p.allowsSpec(spec) {
		return fmt.Errorf("%w: unsupported resolution and duration combination", ErrVideoTaskInvalid)
	}
	if p.SendResolution {
		payload["resolution"] = input.Resolution
	}
	if p.SendAspect {
		payload["aspect_ratio"] = input.AspectRatio
	}
	if p.EncodeSpec != nil {
		p.EncodeSpec(payload, spec)
	}
	return nil
}

func falVideoResultAt(body json.RawMessage, path []string) (falvideo.Result, error) {
	for _, key := range path {
		if key == "0" {
			// Array outputs are priced and delivered as a single file.
			var files []json.RawMessage
			if json.Unmarshal(body, &files) != nil || len(files) != 1 {
				return falvideo.Result{}, fmt.Errorf("expected one media file")
			}
			body = files[0]
			continue
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(body, &object); err != nil {
			return falvideo.Result{}, err
		}
		body = object[key]
	}
	var result falvideo.Result
	if err := json.Unmarshal(body, &result); err != nil {
		return result, err
	}
	if strings.TrimSpace(result.URL) == "" || result.Duration < 0 || result.Width < 0 || result.Height < 0 {
		return result, fmt.Errorf("invalid media output")
	}
	return result, nil
}
