package service

import (
	"encoding/base64"
	"fmt"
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

// Reject client-controlled Queue flags and unpriced native options. In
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

// Resolve the Images size before validation and quoting. Only a declared
// size, exact aspect ratio and matching resolution can reach the wire.
func (p falVideoProfile) resolveImageSize(size string, input *falvideo.Input) error {
	if size == "" || size == "auto" {
		return nil
	}
	invalid := fmt.Errorf("%w: unsupported size for this model", ErrVideoTaskInvalid)
	if input.Resolution != "" || input.AspectRatio != "" {
		return invalid
	}
	if slices.Contains(p.Resolutions, size) {
		input.Resolution = size
		return nil
	}
	w, h, ok := falmodel.PixelSize(size)
	if !ok {
		return invalid
	}
	// A disabled pixel pair must not inherit the auto price, even when the
	// provider's pinned default happens to have the same dimensions.
	if len(p.ImageSizes) != 0 || len(p.AspectRatios) == 0 && p.DefaultResolution == "" {
		return invalid
	}
	if len(p.AspectRatios) > 0 {
		a, b := w, h
		for b != 0 {
			a, b = b, a%b
		}
		input.AspectRatio = fmt.Sprintf("%d:%d", w/a, h/a)
	} else if w != h {
		return invalid
	}
	if p.DefaultResolution != "" {
		input.Resolution = strconv.FormatFloat(float64(max(w, h))/1024, 'f', -1, 64) + "k"
	}
	return nil
}

// Only expose a verified provider result, never the queue reference or key.
func ValidFalImageResultURL(raw string) bool {
	_, ok := falVideoCDN(raw)
	return ok
}
