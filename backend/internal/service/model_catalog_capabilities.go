package service

import (
	"context"
	"slices"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
)

// ModelCapabilities describes the generation operations confirmed for one public ID.
// Input and output modalities are unions across those operations and their targets.
type ModelCapabilities struct {
	Operations       []string `json:"operations"`
	InputModalities  []string `json:"input_modalities,omitempty"`
	OutputModalities []string `json:"output_modalities,omitempty"`
}

type ModelCatalogEntry struct {
	ID           string
	Capabilities *ModelCapabilities
}

type catalogModalities uint8

const (
	catalogText catalogModalities = 1 << iota
	catalogImageInput
	catalogAudio
	catalogVideoInput
)

var catalogModalityNames = [...]struct {
	value catalogModalities
	name  string
}{
	{catalogText, "text"}, {catalogImageInput, "image"}, {catalogAudio, "audio"}, {catalogVideoInput, "video"},
}

func catalogModalitySet(names []string) catalogModalities {
	var set catalogModalities
	for _, name := range names {
		name = strings.ToLower(strings.TrimSpace(name))
		for _, modality := range catalogModalityNames {
			if name == modality.name {
				set |= modality.value
				break
			}
		}
	}
	return set
}

func (m catalogModalities) names() []string {
	var names []string
	for _, modality := range catalogModalityNames {
		if m&modality.value != 0 {
			names = append(names, modality.name)
		}
	}
	return names
}

type catalogVideoCapability struct {
	visible   bool
	supported bool
	inputs    catalogModalities
}

type catalogCapabilities struct {
	text, image, audio bool
	inputs             catalogModalities
	video              catalogVideoCapability
}

func (c *catalogCapabilities) merge(other catalogCapabilities) {
	c.text = c.text || other.text
	c.image = c.image || other.image
	c.audio = c.audio || other.audio
	c.inputs |= other.inputs
	c.video.supported = c.video.supported || other.video.supported
	c.video.inputs |= other.video.inputs
}

func (c catalogCapabilities) public() *ModelCapabilities {
	var out ModelCapabilities
	if c.text {
		out.Operations = append(out.Operations, "text.generate")
		out.OutputModalities = append(out.OutputModalities, "text")
	}
	if c.image {
		out.Operations = append(out.Operations, "image.generate")
		out.OutputModalities = append(out.OutputModalities, "image")
	}
	if c.audio {
		out.Operations = append(out.Operations, "audio.generate")
		out.OutputModalities = append(out.OutputModalities, "audio")
	}
	if c.video.supported {
		out.Operations = append(out.Operations, "video.generate")
		out.OutputModalities = append(out.OutputModalities, "video")
	}
	if len(out.Operations) == 0 {
		return nil
	}
	out.InputModalities = (c.inputs | c.video.inputs).names()
	return &out
}

type catalogModelModalities struct {
	sourceID string
	inputs   catalogModalities
	outputs  catalogModalities
}

type catalogCapabilityResolver struct {
	ctx       context.Context
	channels  *ChannelService
	snapshots map[*Account]*UpstreamModelMetadataSnapshot
}

func newCatalogCapabilityResolver(ctx context.Context, channels *ChannelService) *catalogCapabilityResolver {
	return &catalogCapabilityResolver{ctx: ctx, channels: channels, snapshots: make(map[*Account]*UpstreamModelMetadataSnapshot)}
}

func (r *catalogCapabilityResolver) accountCapabilities(group *Group, a *Account, model, endpoint string, ops catalogOperation, observed catalogModelModalities) catalogCapabilities {
	if r == nil || ops == 0 {
		return catalogCapabilities{}
	}
	// An alias can use different upstream IDs on Images and Responses. Reuse
	// their forwarding rules after the catalog has established account eligibility.
	target := catalogAccountTarget(a, model)
	if r.channels != nil && a.IsOpenAI() {
		mapped := r.channels.ResolveChannelMapping(r.ctx, group.ID, model).MappedModel
		if mapped != model {
			// Scheduling admits the original ID. The channel rewrites it for forwarding.
			model = mapped
			target = strings.TrimSpace(a.GetMappedModel(model))
			ops &= catalogTargetOperations(group, a, model, target)
			// A projection from the upstream list describes the original target.
			observed = catalogModelModalities{}
		}
	}
	var capabilities catalogCapabilities
	if ops&catalogImage != 0 {
		mediaEligible := true
		if a.IsGrok() {
			mediaEligible, _ = a.GrokMediaGenerationEligibility()
		}
		if mediaEligible {
			capabilities.image = true
			capabilities.inputs |= catalogText
			// OpenAI's compatible provider models expose generation through this
			// path too. Claim edits here only for the verified GPT Image family.
			if !a.IsOpenAI() || IsGPTImageGenerationModel(target) {
				capabilities.inputs |= catalogImageInput
			}
		}
	}
	if ops&catalogResponsesImage != 0 {
		capabilities.image = true
		capabilities.inputs |= catalogText | catalogImageInput
	}
	if ops&catalogInference == 0 || !catalogTextEndpoint(a, endpoint) {
		return capabilities
	}
	if a.IsOpenAI() {
		// Chat Completions uses the account mapping. Responses passthrough can
		// send the ID unchanged, so the two routes may have different evidence.
		if endpoint == "" || endpoint == CompositeRouteEndpointResponses {
			responsesTarget := resolveOpenAIAccountUpstreamModelForRequest(a, model, false)
			capabilities.merge(r.textCapabilities(a, responsesTarget, observed))
		}
		if endpoint == CompositeRouteEndpointResponses {
			return capabilities
		}
		target = normalizeOpenAIModelForUpstream(a, resolveOpenAIForwardModel(a, model, ""))
	}
	capabilities.merge(r.textCapabilities(a, target, observed))
	return capabilities
}

func (r *catalogCapabilityResolver) textCapabilities(a *Account, target string, observed catalogModelModalities) catalogCapabilities {
	if target == "" || validateCompatibleImagesModel(target) == nil || grokNativeVideoModel(target) ||
		strings.HasPrefix(strings.ToLower(lastOpenAIModelSegment(target)), "text-embedding-") {
		return catalogCapabilities{}
	}
	// Decode each saved snapshot once per discovery request. It is keyed by
	// the upstream ID, so alias metadata never leaks from another account.
	snapshot, ok := r.snapshots[a]
	if !ok {
		snapshot = a.GetUpstreamModelMetadataSnapshot()
		r.snapshots[a] = snapshot
	}
	var metadata UpstreamModelMetadata
	if snapshot != nil {
		metadata = snapshot.Models[target]
	}
	outputs := catalogModalitySet(metadata.OutputModalities)
	inputs := catalogModalitySet(metadata.InputModalities)
	if metadata.AcceptsVideoInput {
		inputs |= catalogVideoInput
	}
	if observed.sourceID == target {
		inputs |= observed.inputs
		if observed.outputs != 0 {
			outputs = observed.outputs
		}
	}
	if outputs&catalogText == 0 {
		if outputs != 0 || !catalogKnownTextModel(a.Platform, target) {
			return catalogCapabilities{}
		}
		if inputs == 0 {
			inputs = catalogText
			if a.IsOpenAI() && isOpenAICodexImageInputModel(target) {
				inputs |= catalogImageInput
			}
		}
	}
	return catalogCapabilities{text: true, inputs: inputs}
}

func catalogTextEndpoint(a *Account, endpoint string) bool {
	if a.IsOpenAI() && !a.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityChatCompletions) {
		return false
	}
	switch endpoint {
	case "", CompositeRouteEndpointResponses, CompositeRouteEndpointChatCompletions, CompositeRouteEndpointMessages, CompositeRouteEndpointGemini:
		return true
	case CompositeRouteEndpointAny:
		return a.IsSystemOneCapable()
	default:
		// catalogInference also covers embeddings and token counting.
		return false
	}
}

var catalogKnownTextIDs = func() map[string][]string {
	ids := make(map[string][]string)
	for _, platform := range []string{PlatformAnthropic, PlatformOpenAI, PlatformGemini, PlatformAntigravity, PlatformOpenCodeGo, PlatformTypeSafe, PlatformDeepseek, PlatformMiniMax} {
		ids[platform] = catalogDefaultIDs(platform)
	}
	// The default OpenAI list is curated for discovery and omits these text
	// models, which can still be returned by a pinned account or mapped alias.
	ids[PlatformOpenAI] = append(ids[PlatformOpenAI],
		"gpt-5", "gpt-5-mini", "gpt-5-nano", "gpt-5.1", "gpt-5.3-codex", "gpt-4.1", "gpt-4.1-mini", "gpt-4.1-nano",
		"gpt-4o", "gpt-4o-mini", "gpt-3.5-turbo", "o1", "o3", "o3-mini", "o4-mini",
	)
	for _, model := range ids[PlatformAnthropic] {
		if wireID := normalizeVertexAnthropicModelID(model); wireID != model {
			ids[PlatformAnthropic] = append(ids[PlatformAnthropic], wireID)
		}
	}
	return ids
}()

var catalogBedrockTextIDs = func() map[string]struct{} {
	ids := make(map[string]struct{}, len(domain.DefaultBedrockModelMapping))
	for _, id := range domain.DefaultBedrockModelMapping {
		ids[catalogBedrockTextID(id)] = struct{}{}
	}
	return ids
}()

func catalogBedrockTextID(target string) string {
	// Regions change the inference profile prefix, not the model family.
	if isRegionalBedrockModelID(target) {
		_, target, _ = strings.Cut(target, ".")
	}
	return target
}

func catalogKnownTextModel(platform, target string) bool {
	switch platform {
	case PlatformGrok:
		return xai.IsGrokTextResponsesModelID(target)
	case PlatformAnthropic:
		if _, ok := catalogBedrockTextIDs[catalogBedrockTextID(target)]; ok {
			return true
		}
		target = catalogClaudeBaseID(normalizeClaudeCodeLongContextModel(target))
	case PlatformOpenAI:
		target = canonicalizeOpenAIModelAliasSpelling(target)
	case PlatformGemini, PlatformAntigravity:
		if isGeminiImageOutputModel(target) {
			return false
		}
		target = strings.TrimPrefix(target, "models/")
	}
	return slices.Contains(catalogKnownTextIDs[platform], target)
}
