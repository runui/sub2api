// Package falmodel translates a fal Queue OpenAPI document into a small,
// persistable contract. Runtime requests never execute schema-provided URLs.
package falmodel

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/falvideo"
)

// The first option is the default except for ImageSizes, which contains
// explicit alternatives to the endpoint's pinned default.
type Options struct {
	Durations      []int    `json:"durations,omitempty"`
	Resolutions    []string `json:"resolutions,omitempty"`
	ImageSizes     []string `json:"image_sizes,omitempty"`
	AspectRatios   []string `json:"aspect_ratios,omitempty"`
	MaxPromptChars int      `json:"max_prompt_chars,omitempty"`
}

type Profile struct {
	Endpoint         string         `json:"endpoint"`
	Deployment       string         `json:"deployment,omitempty"`
	Output           string         `json:"output"`
	ResultPath       string         `json:"result_path"`
	PromptField      string         `json:"prompt_field"`
	ImageField       string         `json:"image_field,omitempty"`
	ImageArray       bool           `json:"image_array,omitempty"`
	ImageOptional    bool           `json:"image_optional,omitempty"`
	LiteralSizes     []string       `json:"literal_sizes,omitempty"`
	OutputFormats    []string       `json:"output_formats,omitempty"`
	VideoField       string         `json:"video_field,omitempty"`
	DurationEncoding string         `json:"duration_encoding,omitempty"`
	MinPromptChars   int            `json:"min_prompt_chars,omitempty"`
	Fixed            map[string]any `json:"fixed,omitempty"`
	Options          Options        `json:"options"`
}

func (p Profile) Version() string {
	b, _ := json.Marshal(p)
	return fmt.Sprintf("schema-v1-%x", sha256.Sum256(b))
}

func subset[T comparable](selection, allowed []T) bool {
	if (len(selection) == 0) != (len(allowed) == 0) || len(selection) > len(allowed) {
		return false
	}
	for i, value := range selection {
		if !slices.Contains(allowed, value) || slices.Contains(selection[:i], value) {
			return false
		}
	}
	return true
}

// Apply only allows narrowing the upstream contract. A stale editor cannot
// replace wire fields, output paths or pinned values on a newer schema.
func (p *Profile) Apply(o Options) error {
	if !subset(o.Durations, p.Options.Durations) || !subset(o.Resolutions, p.Options.Resolutions) || !subset(o.AspectRatios, p.Options.AspectRatios) ||
		len(o.ImageSizes) > 0 && !subset(o.ImageSizes, p.Options.ImageSizes) ||
		o.MaxPromptChars < max(1, p.MinPromptChars) || o.MaxPromptChars > p.Options.MaxPromptChars {
		return fmt.Errorf("options must stay within the current fal schema")
	}
	p.Options = o
	return nil
}

type schema struct {
	Ref                  string            `json:"$ref"`
	Type                 string            `json:"type"`
	Properties           map[string]schema `json:"properties"`
	Required             []string          `json:"required"`
	Items                *schema           `json:"items"`
	AnyOf                []schema          `json:"anyOf"`
	OneOf                []schema          `json:"oneOf"`
	ImageLimits          imageLimits       `json:"x-fal"`
	Enum                 []any             `json:"enum"`
	Default              any               `json:"default"`
	Minimum, Maximum     *float64
	MultipleOf           float64 `json:"multipleOf"`
	MinItems, MaxItems   *int
	MinLength, MaxLength int
}

type content struct {
	Content map[string]struct {
		Schema schema `json:"schema"`
	} `json:"content"`
}

type document struct {
	Info struct {
		Metadata struct {
			EndpointID string `json:"endpointId"`
		} `json:"x-fal-metadata"`
	} `json:"info"`
	Components struct {
		Schemas map[string]schema `json:"schemas"`
	} `json:"components"`
	Paths map[string]struct {
		Post struct {
			RequestBody content `json:"requestBody"`
		} `json:"post"`
		Get struct {
			Responses map[string]content `json:"responses"`
		} `json:"get"`
	} `json:"paths"`
}

// Only follow local references. Bound traversal even for recursive schemas.
func (d document) resolve(s schema) schema {
	for range 8 {
		if name, ok := strings.CutPrefix(s.Ref, "#/components/schemas/"); ok {
			child := d.Components.Schemas[name]
			child.ImageLimits = child.ImageLimits.intersect(s.ImageLimits)
			if s.Default != nil {
				child.Default = s.Default
			}
			s = child
			continue
		}
		if len(s.AnyOf) == 0 {
			s.AnyOf = s.OneOf
		}
		if len(s.AnyOf) == 2 && (s.AnyOf[0].Type == "null" || s.AnyOf[1].Type == "null") {
			child := s.AnyOf[0]
			if child.Type == "null" {
				child = s.AnyOf[1]
			}
			child.ImageLimits = child.ImageLimits.intersect(s.ImageLimits)
			if s.Default != nil {
				child.Default = s.Default
			}
			s = child
			continue
		}
		return s
	}
	return schema{}
}

func (d document) io() (schema, schema, error) {
	// Public aliases can have an internal deployment name in paths. Pair the
	// submit operation with its own result, excluding queue status and cancel.
	var input, output schema
	for path, op := range d.Paths {
		s := d.resolve(op.Post.RequestBody.Content["application/json"].Schema)
		if s.Properties == nil {
			continue
		}
		if input.Properties != nil {
			return schema{}, schema{}, fmt.Errorf("multiple submit operations")
		}
		input = s
		output = d.resolve(d.Paths[path+"/requests/{request_id}"].Get.Responses["200"].Content["application/json"].Schema)
	}
	if input.Properties == nil || output.Properties == nil {
		return input, output, fmt.Errorf("missing queue input or result schema")
	}
	return input, output, nil
}

func (d document) resultPath(out schema, media string) string {
	for _, key := range []string{media, media + "s", media + "_file", "output", "file"} {
		field := d.resolve(out.Properties[key])
		path := key
		if field.Type == "array" && field.Items != nil {
			if (field.MinItems != nil && *field.MinItems > 1) || (field.MaxItems != nil && *field.MaxItems < 1) {
				continue
			}
			field, path = d.resolve(*field.Items), key+".0"
		}
		if d.resolve(field.Properties["url"]).Type == "string" {
			return path
		}
	}
	return ""
}

// Keep decimal tiers such as 0.5K without accepting arbitrary dotted paths.
var choice = regexp.MustCompile(`^([a-zA-Z0-9][a-zA-Z0-9:_-]{0,31}|(auto_)?[0-9]{1,5}\.[0-9]{1,5}[kK])$`)

func choices(field schema) []string {
	if field.Type != "string" {
		return nil
	}
	var out []string
	for _, item := range field.Enum {
		v, ok := item.(string)
		if !ok || !choice.MatchString(v) || len(out) >= 32 || slices.ContainsFunc(out, func(s string) bool { return strings.EqualFold(s, v) }) {
			return nil
		}
		out = append(out, v)
	}
	if v, ok := field.Default.(string); ok && choice.MatchString(v) {
		if len(field.Enum) == 0 {
			return []string{v}
		}
		if i := slices.Index(out, v); i > 0 {
			out = append([]string{v}, slices.Delete(out, i, i+1)...)
		}
	}
	return out
}

func durationOptions(field schema) ([]int, string) {
	var values []int
	var encoding string
	parse := func(v any) (int, string) {
		s := fmt.Sprint(v)
		e := "integer"
		switch field.Type {
		case "string":
			e = "string"
			if strings.HasSuffix(s, "s") {
				s, e = strings.TrimSuffix(s, "s"), "seconds_suffix"
			}
		case "integer", "number":
		default:
			return 0, ""
		}
		n, err := strconv.Atoi(s)
		if err != nil || strconv.Itoa(n) != s || n <= 0 || n > 3600 || !field.inRange(float64(n)) {
			return 0, ""
		}
		return n, e
	}
	if n, e := parse(field.Default); n > 0 && (len(field.Enum) == 0 || slices.Contains(field.Enum, field.Default)) {
		values, encoding = []int{n}, e
	}
	for _, item := range field.Enum {
		n, e := parse(item)
		if n == 0 || slices.Contains(values, n) || (encoding != "" && encoding != e) {
			continue
		}
		values, encoding = append(values, n), e
		if len(values) > 120 {
			return nil, ""
		}
	}
	if len(field.Enum) == 0 && (field.Type == "integer" || field.Type == "number") && field.Minimum != nil && field.Maximum != nil && *field.Maximum <= 3600 && *field.Maximum >= 1 && *field.Minimum >= 0 && *field.Maximum-*field.Minimum < 120 {
		for n := max(1, int(math.Ceil(*field.Minimum))); n <= int(*field.Maximum); n++ {
			if !slices.Contains(values, n) {
				values, encoding = append(values, n), "integer"
			}
		}
	}
	return values, encoding
}

func (s schema) inRange(v float64) bool {
	return (s.Minimum == nil || v >= *s.Minimum) && (s.Maximum == nil || v <= *s.Maximum)
}

func (d document) imageField(input schema) (string, bool) {
	for _, required := range []bool{true, false} {
		for _, key := range []string{"image_url", "start_image_url", "first_frame_url", "input_image_url", "reference_image_url", "subject_reference_image_url", "reference_image_urls", "image_urls"} {
			if slices.Contains(input.Required, key) != required {
				continue
			}
			s := d.resolve(input.Properties[key])
			if s.Type == "string" {
				return key, false
			}
			if s.Type == "array" && s.Items != nil && d.resolve(*s.Items).Type == "string" && (s.MinItems == nil || *s.MinItems <= 1) && (s.MaxItems == nil || *s.MaxItems >= 1) {
				return key, true
			}
		}
	}
	return "", false
}

// CategoryOutput is also used to offer inspection only for supported templates.
func CategoryOutput(category string) string {
	switch category {
	case "text-to-image", "image-to-image", "image-editing":
		return "image"
	case "text-to-video", "image-to-video", "reference-to-video", "video-to-video", "video-editing":
		return "video"
	case "text-to-speech", "text-to-audio", "text-to-music":
		return "audio"
	}
	return ""
}

// image_size can be a preset or an object. Pin the declared default so a
// provider default change cannot silently alter the size of a priced image.
func fixedImageSize(s schema) (any, error) {
	switch v := s.Default.(type) {
	case nil:
		return nil, nil
	case string:
		if choice.MatchString(v) {
			return v, nil
		}
	case map[string]any:
		width, w := v["width"].(float64)
		height, h := v["height"].(float64)
		if w && h && len(v) == 2 && width > 0 && height > 0 && math.Trunc(width) == width && math.Trunc(height) == height && s.ImageLimits.allows(int(width), int(height)) {
			return v, nil
		}
	}
	return nil, fmt.Errorf("unsupported image_size default")
}

// Infer requires both category and actual I/O evidence. Names alone do not
// establish which fields may be sent or which media can be served.
func Infer(id, category string, raw json.RawMessage) (Profile, error) {
	p := Profile{Endpoint: id, Output: CategoryOutput(category), PromptField: "prompt", Fixed: map[string]any{}}
	if p.Output == "" {
		return p, fmt.Errorf("unsupported fal category %q", category)
	}
	var doc document
	if !falvideo.ValidEndpointID(id) || json.Unmarshal(raw, &doc) != nil {
		return p, fmt.Errorf("invalid fal endpoint or schema")
	}
	in, out, err := doc.io()
	if err != nil {
		return p, err
	}
	// Some public aliases (including H3 Image) have a separate Queue app.
	// Only pin an alternate ID confirmed by both metadata and the submit path.
	if deployment := doc.Info.Metadata.EndpointID; deployment != id && falvideo.ValidEndpointID(deployment) {
		body := doc.Paths["/"+deployment].Post.RequestBody
		if doc.resolve(body.Content["application/json"].Schema).Properties != nil {
			p.Deployment = deployment
		}
	}
	p.ResultPath = doc.resultPath(out, p.Output)
	if p.ResultPath == "" {
		return p, fmt.Errorf("no supported %s file in result", p.Output)
	}
	if p.Output == "audio" && doc.resolve(in.Properties["text"]).Type == "string" {
		p.PromptField = "text"
	}
	prompt := doc.resolve(in.Properties[p.PromptField])
	if prompt.Type != "string" {
		return p, fmt.Errorf("missing text prompt")
	}
	p.MinPromptChars, p.Options.MaxPromptChars = prompt.MinLength, 32768
	if prompt.MaxLength > 0 {
		p.Options.MaxPromptChars = min(prompt.MaxLength, 32768)
	}
	if p.Output == "image" || strings.HasPrefix(category, "image-") || category == "reference-to-video" {
		p.ImageField, p.ImageArray = doc.imageField(in)
		if p.ImageField == "" && category != "text-to-image" {
			return p, fmt.Errorf("requires a supported single image input")
		}
		p.ImageOptional = category == "text-to-image" && p.ImageField != "" && !slices.Contains(in.Required, p.ImageField)
	}
	if strings.HasPrefix(category, "video-") {
		if doc.resolve(in.Properties["video_url"]).Type != "string" {
			return p, fmt.Errorf("requires a single video_url input")
		}
		p.VideoField = "video_url"
	}
	p.Options.Resolutions = choices(doc.resolve(in.Properties["resolution"]))
	p.Options.AspectRatios = choices(doc.resolve(in.Properties["aspect_ratio"]))
	if p.Output == "image" {
		sizeField := doc.resolve(in.Properties["image_size"])
		size, err := fixedImageSize(sizeField)
		if err != nil {
			return p, err
		}
		if size != nil {
			p.Fixed["image_size"] = size
		}
		// Some endpoints let image_size override resolution. Never price one
		// selector while sending the other one to the provider.
		if len(p.Options.Resolutions) == 0 && len(p.Options.AspectRatios) == 0 {
			p.Options.ImageSizes, p.LiteralSizes = doc.imageSizes(sizeField)
		} else if size != nil && len(p.Options.Resolutions) > 0 {
			if slices.Contains(in.Required, "image_size") {
				return p, fmt.Errorf("conflicting image size selectors")
			}
			delete(p.Fixed, "image_size")
		}
		p.OutputFormats = choices(doc.resolve(in.Properties["output_format"]))
		if field, ok := in.Properties["limit_generations"]; ok {
			s := doc.resolve(field)
			if s.Type != "boolean" || len(s.Enum) > 0 && !slices.Contains(s.Enum, any(true)) {
				return p, fmt.Errorf("cannot limit generations")
			}
			p.Fixed["limit_generations"] = true
		}
	} else {
		p.Options.Durations, p.DurationEncoding = durationOptions(doc.resolve(in.Properties["duration"]))
	}
	if max(1, len(p.Options.Durations))*max(1, len(p.Options.Resolutions))*max(1, len(p.Options.AspectRatios)) > 2048 {
		return p, fmt.Errorf("too many output combinations")
	}
	// Pin the number of outputs and expensive optional features. Never let a
	// caller override them by forwarding arbitrary keys from the request.
	for _, key := range []string{"sync_mode", "generate_audio", "generate_audio_switch", "multi_shots", "generate_multi_clip_switch"} {
		if s := doc.resolve(in.Properties[key]); s.Type == "boolean" {
			if len(s.Enum) > 0 && !slices.Contains(s.Enum, any(false)) {
				return p, fmt.Errorf("cannot disable %s", key)
			}
			p.Fixed[key] = false
		}
	}
	counts := []string{"num_images", "num_videos", "num_outputs"}
	if p.Output == "image" {
		counts = append(counts, "max_images")
	}
	for _, key := range counts {
		if _, ok := in.Properties[key]; !ok {
			continue
		}
		s := doc.resolve(in.Properties[key])
		if s.Type != "integer" || !s.inRange(1) || (len(s.Enum) > 0 && !slices.Contains(s.Enum, any(float64(1)))) {
			return p, fmt.Errorf("cannot request one %s", key)
		}
		p.Fixed[key] = float64(1)
	}
	for _, key := range in.Required {
		_, pinned := p.Fixed[key]
		if pinned || key == p.PromptField || key == p.ImageField || key == p.VideoField ||
			key == "duration" && p.DurationEncoding != "" || key == "resolution" && len(p.Options.Resolutions) > 0 || key == "aspect_ratio" && len(p.Options.AspectRatios) > 0 {
			continue
		}
		s := doc.resolve(in.Properties[key])
		if v, ok := s.Default.(string); ok && choice.MatchString(v) && slices.Contains(choices(s), v) && !strings.Contains(strings.ToLower(key), "url") {
			p.Fixed[key] = v
		} else if v, ok := s.Default.(bool); ok && s.Type == "boolean" {
			p.Fixed[key] = v
		} else {
			return p, fmt.Errorf("unsupported required field %.80q", key)
		}
	}
	return p, p.Apply(p.Options)
}
