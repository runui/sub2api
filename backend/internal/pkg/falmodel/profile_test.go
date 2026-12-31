package falmodel

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// fal aliases can point at a differently named deployment. Only the submit
// and result operations, never QueueStatus or unrelated schemas, define I/O.
const queueDoc = `{
 "paths":{
   "/internal/job":{"post":{"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/In"}}}}}},
   "/internal/job/requests/{request_id}":{"get":{"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Out"}}}}}}}
 },
 "components":{"schemas":{
   "In":{"required":["prompt","start_image_url"],"properties":{
     "prompt":{"type":"string","maxLength":2000},"start_image_url":{"type":"string"},
     "duration":{"type":"string","enum":["4s","6s","8s"],"default":"6s"},
     "resolution":{"type":"string","enum":["480P","768P"],"default":"768P"},
     "generate_audio":{"type":"boolean","default":true},"sync_mode":{"type":"boolean"}
   }},
   "Out":{"properties":{"video":{"$ref":"#/components/schemas/File"}}},
   "File":{"properties":{"url":{"type":"string"}}}
 }}
}`

func TestInferVideoAndRestrictDefaults(t *testing.T) {
	p, err := Infer("owner/new/video", "image-to-video", json.RawMessage(queueDoc))
	require.NoError(t, err)
	require.Equal(t, "start_image_url", p.ImageField)
	require.Equal(t, "seconds_suffix", p.DurationEncoding)
	require.Equal(t, []int{6, 4, 8}, p.Options.Durations)
	require.Equal(t, []string{"768P", "480P"}, p.Options.Resolutions)
	require.Equal(t, map[string]any{"sync_mode": false, "generate_audio": false}, p.Fixed)
	for _, o := range []Options{
		{Durations: []int{6, 6}, Resolutions: []string{"768P"}, MaxPromptChars: 100},
		{Durations: []int{10}, Resolutions: []string{"768P"}, MaxPromptChars: 100},
		{Durations: []int{8}, Resolutions: []string{"4K"}, MaxPromptChars: 100},
		{Durations: []int{8}, Resolutions: []string{"480P"}, MaxPromptChars: 2001},
		{Durations: []int{6}, MaxPromptChars: 100},
	} {
		require.Error(t, p.Apply(o))
	}
	version := p.Version()
	require.NoError(t, p.Apply(Options{Durations: []int{4, 8}, Resolutions: []string{"480P"}, MaxPromptChars: 1500}))
	require.NotEqual(t, version, p.Version())
}

func TestInferRejectsUnrepresentableInputsAndResults(t *testing.T) {
	for _, doc := range []string{
		strings.Replace(queueDoc, `"prompt","start_image_url"`, `"prompt","start_image_url","end_image_url"`, 1),
		strings.ReplaceAll(queueDoc, `"start_image_url":{"type":"string"}`, `"start_image_url":{"type":"array","minItems":2,"items":{"type":"string"}}`),
		strings.ReplaceAll(queueDoc, `#/components/schemas/File`, `https://example.com/files`),
		strings.ReplaceAll(queueDoc, `#/components/schemas/File`, `#/components/schemas/Out`),
		strings.ReplaceAll(queueDoc, `"url":`, `"base64":`),
		strings.ReplaceAll(queueDoc, `"sync_mode":{"type":"boolean"}`, `"num_outputs":{"type":"integer","minimum":2}`),
		strings.ReplaceAll(queueDoc, `"sync_mode":{"type":"boolean"}`, `"sync_mode":{"type":"boolean","enum":[true]}`),
		strings.ReplaceAll(queueDoc, `"video":{"$ref":"#/components/schemas/File"}`, `"videos":{"type":"array","minItems":2,"items":{"$ref":"#/components/schemas/File"}}`),
	} {
		_, err := Infer("owner/app", "image-to-video", json.RawMessage(doc))
		require.Error(t, err)
	}
	for _, id := range []string{"https://other.test/owner/app", "owner/../app", "owner/app?key=x", "owner/app/requests/abc", "owner/app%2Fabc"} {
		_, err := Infer(id, "image-to-video", json.RawMessage(queueDoc))
		require.Error(t, err)
	}
}

func TestInferH3ImageSize(t *testing.T) {
	doc := strings.NewReplacer(`"prompt","start_image_url"`, `"prompt"`, `"video":`, `"image":`, `"resolution":{"type":"string","enum":["480P","768P"],"default":"768P"}`, `"image_size":{"anyOf":[{"type":"object"},{"type":"string"}],"default":{"width":2048,"height":2048}}`).Replace(queueDoc)
	p, err := Infer("minimax/h3-image/text-to-image", "text-to-image", json.RawMessage(doc))
	require.NoError(t, err)
	require.Empty(t, p.Options.Resolutions)
	require.Empty(t, p.Options.Durations)
	require.Equal(t, map[string]any{"width": float64(2048), "height": float64(2048)}, p.Fixed["image_size"])
	_, err = Infer(p.Endpoint, "text-to-image", json.RawMessage(strings.Replace(doc, `"height":2048`, `"height":0`, 1)))
	require.Error(t, err)
}

func TestInferVideoEditingAndAudio(t *testing.T) {
	doc := strings.ReplaceAll(queueDoc, "start_image_url", "video_url")
	doc = strings.Replace(doc, `"type":"string","enum":["4s","6s","8s"],"default":"6s"`, `"type":"number","minimum":0.92,"maximum":4,"default":3`, 1)
	p, err := Infer("owner/edit", "video-to-video", json.RawMessage(doc))
	require.NoError(t, err)
	require.Equal(t, "video_url", p.VideoField)
	require.Equal(t, []int{3, 1, 2, 4}, p.Options.Durations)
	doc = strings.NewReplacer(`"prompt","start_image_url"`, `"text"`, `"prompt":`, `"text":`, `"video":`, `"audio":`).Replace(queueDoc)
	p, err = Infer("owner/tts", "text-to-audio", json.RawMessage(doc))
	require.NoError(t, err)
	require.Equal(t, "text", p.PromptField)
	require.Equal(t, "audio", p.ResultPath)
}

func TestInferImageSizeLimitsAndPresetOptions(t *testing.T) {
	// A shared ImageSize definition can have stricter endpoint-local bounds.
	doc := strings.NewReplacer(`"prompt","start_image_url"`, `"prompt"`, `"video":`, `"image":`,
		`"resolution":{"type":"string","enum":["480P","768P"],"default":"768P"}`, `"image_size":{
			"oneOf":[{"$ref":"#/components/schemas/ImageSize"},{"type":"string","enum":["auto","auto_1.5K","auto_2K"]}],
			"x-fal":{"min_area":921600,"max_area":8294400,"max_aspect_ratio":1.5},"default":"auto_2K"},
			"output_format":{"type":"string","enum":["jpeg","png"],"default":"png"},"max_images":{"type":"integer","minimum":1}`,
		`"In":{`, `"ImageSize":{"properties":{"width":{"type":"integer","minimum":900},"height":{"type":"integer"}}},"In":{`).Replace(queueDoc)
	p, err := Infer("owner/any-image", "text-to-image", json.RawMessage(doc))
	require.NoError(t, err)
	require.True(t, p.ImageOptional)
	require.Equal(t, []string{"png", "jpeg"}, p.OutputFormats)
	require.Equal(t, "auto_2K", p.Fixed["image_size"])
	require.Equal(t, float64(1), p.Fixed["max_images"])
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	var cached Profile
	require.NoError(t, json.Unmarshal(raw, &cached))
	for _, size := range []string{"auto_1.5k", "1536x1024", "1440x1200"} {
		_, ok := cached.ImageSize.Encode(size)
		require.True(t, ok, size)
	}
	for _, size := range []string{"512x512", "4096x4096", "720x1280", "1920x1080"} {
		_, ok := cached.ImageSize.Encode(size)
		require.False(t, ok, size)
	}
	_, err = Infer(p.Endpoint, "text-to-image", json.RawMessage(strings.Replace(doc, `"minimum":1}`, `"minimum":2}`, 1)))
	require.Error(t, err)
}

func TestInferImageSizeInheritedConstraintsAndLiteralPixels(t *testing.T) {
	doc := strings.NewReplacer(`"prompt","start_image_url"`, `"prompt"`, `"video":`, `"image":`,
		`"resolution":{"type":"string","enum":["480P","768P"],"default":"768P"}`, `"image_size":{
			"$ref":"#/components/schemas/Size","x-fal":{"max_height":1536},"default":"1024x1024"}`,
		`"In":{`, `"Size":{"x-fal":{"max_width":1600,"max_height":2048},"anyOf":[
			{"properties":{"width":{"type":"integer","multipleOf":512},"height":{"type":"integer","multipleOf":512}}},
			{"type":"string","enum":["1024x1024","2048x2048"]}]},"In":{`).Replace(queueDoc)
	p, err := Infer("owner/image", "text-to-image", json.RawMessage(doc))
	require.NoError(t, err)
	v, ok := p.ImageSize.Encode("1024x1024")
	require.True(t, ok)
	require.Equal(t, "1024x1024", v)
	v, ok = p.ImageSize.Encode("1024x1536")
	require.True(t, ok)
	require.Equal(t, map[string]int{"width": 1024, "height": 1536}, v)
	for _, size := range []string{"1024x1535", "1536x2048", "2048x1024", "2048x2048"} {
		_, ok = p.ImageSize.Encode(size)
		require.False(t, ok, size)
	}
}
