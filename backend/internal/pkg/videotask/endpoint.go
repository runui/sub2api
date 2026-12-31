package videotask

// Default ingress paths for tasks without an explicit origin. Video submissions
// through the older /videos aliases are recorded under VideoGenerationPath.
const (
	VideoGenerationPath = "/v1/videos/generations"
	ImageGenerationPath = "/v1/media/image/generations"
	AudioGenerationPath = "/v1/media/audio/generations"
)

// MediaOutput identifies the dedicated media routes. An empty string keeps
// historical video requests on their original routing and replay path.
func MediaOutput(path string) string {
	switch path {
	case ImageGenerationPath:
		return "image"
	case AudioGenerationPath:
		return "audio"
	}
	return ""
}
