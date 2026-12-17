package service

import (
	"context"
	"maps"
	"slices"
	"strings"
)

func (s *GatewayService) videoModelAccounts(ctx context.Context, groupID int64, model string) ([]Account, error) {
	if s == nil || s.accountRepo == nil {
		return nil, nil
	}
	platforms := slices.Sorted(maps.Keys(providerModelCapabilities["video.generate"]))
	accounts, err := s.accountRepo.ListModelAvailabilityCandidates(ctx, &groupID, platforms, false)
	if err != nil {
		return nil, err
	}
	return bindFalProfiles(ctx, s.accountRepo, accounts, model)
}

func (s *GatewayService) resolveVideoModelOwnership(ctx context.Context, groupID int64, model string) (CompositeModelOwnership, error) {
	accounts, err := s.videoModelAccounts(ctx, groupID, model)
	if err != nil {
		return CompositeModelOwnership{}, err
	}
	return videoModelOwnership(accounts, model), nil
}

// Resolve the winning video route before checking its target account. A route
// with no usable target must not fall back to an unrelated account mapping.
func catalogVideoSupport(group *Group, ownershipAccounts, eligibleAccounts []Account, routes []CompositeModelRoute, model string) catalogVideoCapability {
	platform, target := "", model
	if route, ok := matchCompositeRoute(routes, model, CompositeRouteEndpointVideos); ok {
		platform = route.TargetPlatform
		target = firstNonEmpty(strings.TrimSpace(route.UpstreamModel), model)
	} else if ownership := videoModelOwnership(ownershipAccounts, model); ownership.Matched {
		platform = ownership.TargetPlatform
	}
	switch platform {
	case PlatformGrok:
		if group.Platform != PlatformGrok && group.Platform != PlatformComposite {
			return catalogVideoCapability{}
		}
	case PlatformFal:
		if group.IsSubscriptionType() {
			return catalogVideoCapability{}
		}
	default:
		return catalogVideoCapability{}
	}
	matches := providerModelCapabilities["video.generate"][platform]
	var support catalogVideoCapability
	for i := range eligibleAccounts {
		account := &eligibleAccounts[i]
		if account.Platform != platform {
			continue
		}
		if platform == PlatformGrok {
			if matches(account, target) && account.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityGrokVideoGeneration) {
				support.visible = true
				// Unobserved OAuth accounts remain scheduler candidates for the
				// billing probe. Discovery does not run that probe or claim access.
				if eligible, _ := account.GrokMediaGenerationEligibility(); eligible {
					support.supported = true
					support.inputs |= catalogText | catalogImageInput
				}
			}
			continue
		}
		if upstream, ok := falVideoAccountModel(account, target); ok {
			support.visible = true
			support.supported = true
			support.inputs |= catalogText
			// The legacy Imagine adapter chooses its endpoint from the input.
			// Other fal IDs have fixed profiles, including whether image is accepted.
			profile, builtIn := falVideoProfiles[upstream]
			if !builtIn {
				profile = account.falProfiles[upstream]
			}
			if upstream == falVideoUpstreamModel || profile.ImageField != "" {
				support.inputs |= catalogImageInput
			}
			if profile.VideoField != "" {
				support.inputs |= catalogVideoInput
			}
		}
	}
	return support
}

func videoModelOwnership(accounts []Account, model string) CompositeModelOwnership {
	var ownership CompositeModelOwnership
	for _, account := range accounts {
		// Rate limits and busy slots affect scheduling, not model ownership.
		matches := providerModelCapabilities["video.generate"][account.Platform]
		if matches == nil || !matches(&account, model) {
			continue
		}
		if ownership.Matched && ownership.TargetPlatform != account.Platform {
			return CompositeModelOwnership{Ambiguous: true}
		}
		ownership.TargetPlatform, ownership.Matched = account.Platform, true
	}
	return ownership
}

func supportsVideoRoutePlatform(platform string) bool {
	return providerModelCapabilities["video.generate"][platform] != nil
}

func (a *Account) SupportsNativeVideoModel(model string) bool {
	if a == nil || a.Platform != PlatformGrok || model == "" || !a.IsModelSupported(model) {
		return false
	}
	return grokNativeVideoModel(a.GetMappedModel(model))
}
