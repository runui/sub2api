package service

import (
	"context"
	"slices"
)

func (s *GatewayService) resolveFalImageOwnership(ctx context.Context, groupID int64, model string) (CompositeModelOwnership, error) {
	if s == nil || s.accountRepo == nil {
		return CompositeModelOwnership{}, nil
	}
	// Match the account restrictions used for discovery and submission. In
	// particular a fal API key must not displace an OAuth-only image route.
	group := s.groupFromContext(ctx, groupID)
	if group != nil && group.IsSubscriptionType() {
		return CompositeModelOwnership{}, nil
	}
	accounts, err := s.accountRepo.ListModelAvailabilityCandidates(ctx, &groupID, []string{PlatformFal}, false)
	if err != nil {
		return CompositeModelOwnership{}, err
	}
	if group != nil {
		accounts = catalogEligibleAccounts(group, accounts)
	}
	accounts, err = bindFalProfiles(ctx, s.accountRepo, accounts, model)
	if err != nil {
		return CompositeModelOwnership{}, err
	}
	if !slices.ContainsFunc(accounts, func(a Account) bool {
		_, ok := falAccountModel(&a, model, "image")
		return ok
	}) {
		return CompositeModelOwnership{}, nil
	}
	// A text mapping with the same public ID cannot serve Images. Check the
	// same model and endpoint capabilities as the public catalog before
	// reporting a conflict. Wildcards remain a fallback.
	owner := CompositeModelOwnership{Matched: true, TargetPlatform: PlatformFal, RequiredClaimStrength: CompositeClaimExplicit}
	platforms := []string{PlatformOpenAI, PlatformGrok}
	if group != nil && group.Platform != PlatformComposite {
		if !slices.Contains(platforms, group.Platform) {
			return owner, nil
		}
		platforms = []string{group.Platform}
	}
	other, err := s.accountRepo.ListModelAvailabilityCandidates(ctx, &groupID, platforms, false)
	if err != nil {
		return CompositeModelOwnership{}, err
	}
	if group != nil {
		other = catalogEligibleAccounts(group, other)
	}
	for i := range other {
		a := &other[i]
		if (a.IsOpenAI() || a.IsGrok()) && CompositeAccountClaimStrength(a, model) == CompositeClaimExplicit && catalogAccountOperations(nil, a, model, model)&catalogImage != 0 {
			owner.Ambiguous = true
			break
		}
	}
	return owner, nil
}

// ResolveFalImageMapping also supports balance groups with a concrete platform.
// It never expands a wildcard, guesses an endpoint suffix or authorizes an
// unbound account. Scheduling and pricing are checked again at submission.
func (r *CompositeRouteResolver) ResolveFalImageMapping(ctx context.Context, groupID int64, model string) (CompositeRouteDecision, error) {
	var decision CompositeRouteDecision
	if r == nil || r.falImageResolver == nil || groupID <= 0 || model == "" {
		return decision, nil
	}
	owner, err := r.falImageResolver(ctx, groupID, model)
	if err != nil || !owner.Matched {
		return decision, err
	}
	if owner.Ambiguous {
		return CompositeRouteDecision{GroupID: groupID, PublicModel: model, Endpoint: CompositeRouteEndpointImages, Reason: CompositeRouteReasonAmbiguous}, nil
	}
	return CompositeRouteDecision{Matched: true, GroupID: groupID, TargetPlatform: PlatformFal, Source: CompositeRouteSourceAccount,
		PublicModel: model, UpstreamModel: model, Endpoint: CompositeRouteEndpointImages, RequiredClaimStrength: CompositeClaimExplicit}, nil
}
