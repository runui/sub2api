package falmodel

import (
	"fmt"
	"math"
	"slices"
	"strings"
)

// fal publishes endpoint-specific limits alongside a shared ImageSize $ref.
// The referenced width and height bounds alone can be much less restrictive.
type imageLimits struct {
	MinWidth  int     `json:"min_width"`
	MaxWidth  int     `json:"max_width"`
	MinHeight int     `json:"min_height"`
	MaxHeight int     `json:"max_height"`
	MinArea   int     `json:"min_area"`
	MaxArea   int     `json:"max_area"`
	MinAspect float64 `json:"min_aspect_ratio"`
	MaxAspect float64 `json:"max_aspect_ratio"`
}

// A local constraint on one dimension must not remove an inherited area or
// aspect bound. Missing maxima are encoded as zero in fal's extension.
func (l imageLimits) intersect(other imageLimits) imageLimits {
	return imageLimits{
		MinWidth: max(l.MinWidth, other.MinWidth), MaxWidth: smallerBound(l.MaxWidth, other.MaxWidth),
		MinHeight: max(l.MinHeight, other.MinHeight), MaxHeight: smallerBound(l.MaxHeight, other.MaxHeight),
		MinArea: max(l.MinArea, other.MinArea), MaxArea: smallerBound(l.MaxArea, other.MaxArea),
		MinAspect: max(l.MinAspect, other.MinAspect), MaxAspect: smallerBound(l.MaxAspect, other.MaxAspect),
	}
}

func smallerBound[T int | float64](a, b T) T {
	if a == 0 || b == 0 {
		return max(a, b)
	}
	return min(a, b)
}

func (l imageLimits) allows(w, h int) bool {
	ratio := float64(w) / float64(h)
	return w >= l.MinWidth && (l.MaxWidth == 0 || w <= l.MaxWidth) &&
		h >= l.MinHeight && (l.MaxHeight == 0 || h <= l.MaxHeight) &&
		w*h >= l.MinArea && (l.MaxArea == 0 || w*h <= l.MaxArea) &&
		ratio >= l.MinAspect && (l.MaxAspect == 0 || ratio <= l.MaxAspect)
}

// ImageSize caches the wire format and bounds of image_size. Validate pixel
// pairs at request time so every legal dimension uses the same Images API.
type ImageSize struct {
	Presets []string      `json:"presets,omitempty"`
	Pixels  []pixelBounds `json:"pixels,omitempty"`
}

type pixelBounds struct {
	Limits        imageLimits `json:"limits"`
	Width, Height dimension
}

type dimension struct {
	Minimum, Maximum *float64
	MultipleOf       float64
	Enum             []any
}

func (d document) imageSize(field schema) *ImageSize {
	var size ImageSize
	for _, variant := range append([]schema{field}, field.AnyOf...) {
		s := d.resolve(variant)
		limits := field.ImageLimits.intersect(s.ImageLimits)
		if s.Type == "string" {
			for _, preset := range choices(s) {
				if w, h, ok := PixelSize(strings.ToLower(preset)); ok && !limits.allows(w, h) {
					continue
				}
				size.Presets = append(size.Presets, preset)
			}
			continue
		}
		width, height := d.resolve(s.Properties["width"]), d.resolve(s.Properties["height"])
		if width.Type != "integer" || height.Type != "integer" || slices.ContainsFunc(s.Required, func(k string) bool { return k != "width" && k != "height" }) {
			continue
		}
		size.Pixels = append(size.Pixels, pixelBounds{Limits: limits,
			Width:  dimension{width.Minimum, width.Maximum, width.MultipleOf, width.Enum},
			Height: dimension{height.Minimum, height.Maximum, height.MultipleOf, height.Enum}})
	}
	if len(size.Presets)+len(size.Pixels) == 0 {
		return nil
	}
	return &size
}

func (s *ImageSize) Encode(size string) (any, bool) {
	// A literal enum like "1024x1024" must remain a string even when an
	// object with the same dimensions is also valid.
	for _, preset := range s.Presets {
		if strings.EqualFold(size, preset) {
			return preset, true
		}
	}
	w, h, ok := PixelSize(size)
	if ok {
		for _, b := range s.Pixels {
			if b.Limits.allows(w, h) && b.Width.accepts(w) && b.Height.accepts(h) {
				return map[string]int{"width": w, "height": h}, true
			}
		}
	}
	return nil, false
}

func (s dimension) accepts(v int) bool {
	return (s.Minimum == nil || float64(v) >= *s.Minimum) && (s.Maximum == nil || float64(v) <= *s.Maximum) &&
		(s.MultipleOf == 0 || math.Mod(float64(v), s.MultipleOf) == 0) &&
		(len(s.Enum) == 0 || slices.Contains(s.Enum, any(float64(v))))
}

func PixelSize(size string) (int, int, bool) {
	var w, h int
	_, err := fmt.Sscanf(size, "%dx%d", &w, &h)
	return w, h, err == nil && w > 0 && h > 0 && w <= 16384 && h <= 16384 && fmt.Sprintf("%dx%d", w, h) == size
}
