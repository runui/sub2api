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

// A price must exist before a client can select a non-default size. Enumerate
// a finite set for object schemas so the existing group editor can price it.
func (d document) imageSizes(field schema) (sizes, literals []string) {
	add := func(key string) {
		// auto always denotes the original, pinned default in existing rules.
		if !strings.EqualFold(key, "auto") && !slices.ContainsFunc(sizes, func(v string) bool { return strings.EqualFold(v, key) }) {
			sizes = append(sizes, key)
		}
	}
	for _, variant := range append([]schema{field}, field.AnyOf...) {
		s := d.resolve(variant)
		limits := field.ImageLimits.intersect(s.ImageLimits)
		if s.Type == "string" {
			for _, preset := range choices(s) {
				// A literal enum like "1024x1024" must remain a string even
				// though it shares a price key with the object representation.
				if w, h, ok := PixelSize(strings.ToLower(preset)); ok {
					if !limits.allows(w, h) {
						continue
					}
					literals = append(literals, preset)
				}
				add(preset)
			}
			continue
		}
		width, height := d.resolve(s.Properties["width"]), d.resolve(s.Properties["height"])
		if width.Type != "integer" || height.Type != "integer" || slices.ContainsFunc(s.Required, func(k string) bool { return k != "width" && k != "height" }) {
			continue
		}
		for _, size := range []string{"512x512", "1024x1024", "1024x1536", "1536x1024", "1024x1792", "1792x1024", "1280x720", "720x1280", "1920x1080", "1080x1920", "2048x2048", "4096x4096"} {
			w, h, _ := PixelSize(size)
			// Some legacy schemas only document tighter constraints in prose.
			// Offer extreme sizes only when machine-readable bounds cover them.
			if w*h < 921600 && limits.MinArea == 0 || w*h > 2048*2048 && limits.MaxArea == 0 {
				continue
			}
			if limits.allows(w, h) && width.acceptsDimension(w) && height.acceptsDimension(h) {
				add(size)
			}
		}
	}
	return sizes, literals
}

func (s schema) acceptsDimension(v int) bool {
	return s.inRange(float64(v)) && (s.MultipleOf == 0 || math.Mod(float64(v), s.MultipleOf) == 0) &&
		(len(s.Enum) == 0 || slices.Contains(s.Enum, any(float64(v))))
}

func PixelSize(size string) (int, int, bool) {
	var w, h int
	_, err := fmt.Sscanf(size, "%dx%d", &w, &h)
	return w, h, err == nil && w > 0 && h > 0 && w <= 16384 && h <= 16384 && fmt.Sprintf("%dx%d", w, h) == size
}
