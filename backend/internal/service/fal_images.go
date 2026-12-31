package service

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/falmodel"
	"github.com/Wei-Shaw/sub2api/internal/pkg/falvideo"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func falImageField(name string) bool {
	switch name {
	case "model", "prompt", "size", "n", "response_format", "output_format", "stream", "user":
		return true
	}
	return false
}

// Reject client-controlled Queue flags and unknown native options. In
// particular the shared JSON parser otherwise coerces fractional n to int.
func validateFalImageJSON(body []byte, req *OpenAIImagesRequest) error {
	var err error
	gjson.ParseBytes(body).ForEach(func(k, v gjson.Result) bool {
		name := k.String()
		switch name {
		case "image", "images", "stream": // validated by the common Images parser
		case "image_url":
			var source string
			source, err = extractOpenAIImagesJSONInputURL(v, name)
			if err == nil && source != "" {
				req.InputImageURLs = append(req.InputImageURLs, source)
			}
		case "n":
			if v.Type != gjson.Number || v.Raw != "1" {
				err = fmt.Errorf("fal images require n=1")
			}
		default:
			if !falImageField(name) || v.Type != gjson.String {
				err = fmt.Errorf("invalid or unsupported fal image field %.64q", name)
			}
		}
		return err == nil
	})
	return err
}

// ParseFalImagesRequest is used only after resolving an explicit fal mapping.
// The model name is never interpreted as an arbitrary Queue URL.
func ParseFalImagesRequest(c *gin.Context, body []byte) (VideoTaskRequest, string, error) {
	var req VideoTaskRequest
	p, err := parseImagesRequest(c, body, true)
	if err != nil {
		return req, "", err
	}
	if !p.ExplicitModel || p.Prompt == "" {
		return req, "", fmt.Errorf("model and prompt are required")
	}
	if p.Stream || p.N != 1 || len(p.InputImageURLs)+len(p.Uploads) > 1 {
		return req, "", fmt.Errorf("fal images support a single source, n=1 and stream=false")
	}
	if p.ResponseFormat != "" && p.ResponseFormat != "url" && p.ResponseFormat != "b64_json" {
		return req, "", fmt.Errorf("response_format must be url or b64_json")
	}
	ctx := c.Request.Context()
	public, _ := RequestedPublicModelFromContext(ctx)
	target, _ := ResolvedUpstreamModelFromContext(ctx)
	req = VideoTaskRequest{MediaType: "image", InboundEndpoint: p.Endpoint, Prompt: p.Prompt,
		Model: firstNonEmpty(public, p.Model), RoutingModel: firstNonEmpty(target, p.Model),
		ImageSize: strings.ToLower(p.Size), OutputFormat: strings.ToLower(p.OutputFormat)}
	if strings.HasSuffix(c.FullPath(), "/async") || strings.HasSuffix(c.Request.URL.Path, "/async") {
		req.InboundEndpoint += "/async"
	}
	// Normalize uploads before moderation so the reviewed bytes and the fal
	// input are identical. Keep large data URIs out of task rows and logs.
	var data []byte
	if len(p.Uploads) > 0 {
		data = p.Uploads[0].Data
	} else if len(p.InputImageURLs) > 0 {
		source := p.InputImageURLs[0]
		if strings.HasPrefix(source, "data:") {
			data, _, err = (&ImageResultUploader{}).decodeImageDataURL(source)
			if err != nil {
				return req, "", fmt.Errorf("invalid image data URL")
			}
		} else {
			req.ImageURL = source
		}
	}
	if p.HasImageInputs() && req.ImageURL == "" {
		ct := detectedImageContentType(data)
		if int64(len(data)) > defaultImageMaxDownloadBytes || (ct != "image/png" && ct != "image/jpeg" && ct != "image/webp") {
			return req, "", fmt.Errorf("expected a PNG, JPEG or WebP image up to 32 MiB")
		}
		prefix := "data:" + ct + ";base64,"
		size := len(prefix) + base64.StdEncoding.EncodedLen(len(data))
		if err := pkghttputil.ReserveRequestBodyMemory(ctx, int64(size)); err != nil {
			return req, "", err
		}
		// Write directly into the retained string to avoid another base64 copy.
		var encoded strings.Builder
		encoded.Grow(size)
		encoded.WriteString(prefix)
		encoder := base64.NewEncoder(base64.StdEncoding, &encoded)
		_, _ = encoder.Write(data)
		_ = encoder.Close()
		req.inlineImage = encoded.String()
	}
	if _, err := validateVideoTaskInput(req); err != nil {
		return req, "", err
	}
	return req, firstNonEmpty(p.ResponseFormat, "url"), nil
}

// Return a native image_size when possible. Otherwise populate the resolution
// and aspect ratio to validate against the model's alternatives. A single
// request must never send both selectors, even when both have defaults.
func (p falVideoProfile) resolveImageSize(size string, input *falvideo.Input) (any, error) {
	if size == "" || size == "auto" {
		return nil, nil
	}
	invalid := fmt.Errorf("%w: unsupported size for this model", ErrVideoTaskInvalid)
	if input.Resolution != "" || input.AspectRatio != "" {
		return nil, invalid
	}
	if slices.Contains(p.Resolutions, size) {
		input.Resolution = size
		return nil, nil
	}
	if p.ImageSize != nil {
		if encoded, ok := p.ImageSize.Encode(size); ok {
			return encoded, nil
		}
	}
	w, h, ok := falmodel.PixelSize(size)
	if !ok || len(p.AspectRatios) == 0 && p.DefaultResolution == "" {
		return nil, invalid
	}
	if len(p.AspectRatios) > 0 {
		a, b := w, h
		for b != 0 {
			a, b = b, a%b
		}
		input.AspectRatio = fmt.Sprintf("%d:%d", w/a, h/a)
	} else if w != h {
		return nil, invalid
	}
	if p.DefaultResolution != "" {
		input.Resolution = strconv.FormatFloat(float64(max(w, h))/1024, 'f', -1, 64) + "k"
	}
	return nil, nil
}

// Quote the public model before enqueueing. Prefer explicit dimensions, then
// the actual resolution or pinned default sent to fal. Unknown sizes follow
// the shared Images default. The completion worker never re-prices a task.
func (s *FalVideoService) quoteImage(ctx context.Context, req VideoTaskRequest, profile falVideoProfile, input falvideo.Input, multiplier float64) (string, *CostBreakdown, error) {
	if s.gateway == nil || s.gateway.billingService == nil {
		return "", nil, ErrVideoTaskTemporarilyUnavailable
	}
	size := req.ImageSize
	if size == "" || size == "auto" {
		size = input.Resolution
		if size == "" {
			switch v := profile.FixedFields["image_size"].(type) {
			case string:
				size = v
			case map[string]any:
				size = fmt.Sprintf("%vx%v", v["width"], v["height"])
			}
		}
	}
	result := &ForwardResult{ImageCount: 1, ImageSize: falImageBillingTier(size), ImageEndpoint: true}
	cost := s.gateway.calculateImageCostWithPolicy(ctx, result, req.APIKey, req.Model, multiplier, true)
	if cost == nil || cost.BillingMode == "" || cost.ActualCost < 0 || math.IsNaN(cost.ActualCost) || math.IsInf(cost.ActualCost, 0) {
		return "", nil, ErrVideoTaskTemporarilyUnavailable
	}
	cost.ActualCost = QuantizeUsageBillingAmount(cost.ActualCost)
	return size, cost, nil
}

func falImageBillingTier(size string) string {
	return NormalizeImageBillingTierOrDefault(falImageBillingSize(size))
}

// Normalize fal presets and fractional resolutions for both quoting and usage
// reporting. Preserve unknown presets so the shared resolver marks them as
// defaults when the output file doesn't include dimensions.
func falImageBillingSize(size string) string {
	v := strings.TrimPrefix(strings.ToLower(size), "auto_")
	if k, ok := strings.CutSuffix(v, "k"); ok {
		if n, err := strconv.ParseFloat(k, 64); err == nil && n > 0 && n <= 16384 {
			edge := int(math.Ceil(n * 1024))
			return fmt.Sprintf("%dx%d", edge, edge)
		}
	}
	return size
}

// Only expose a verified provider result, never the queue reference or key.
func ValidFalImageResultURL(raw string) bool {
	_, ok := falVideoCDN(raw)
	return ok
}
