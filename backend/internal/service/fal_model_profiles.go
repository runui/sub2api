package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/falmodel"
	"github.com/Wei-Shaw/sub2api/internal/pkg/falvideo"
)

type FalProfileRepository interface {
	// A nil filter requests all profiles for the administration catalogs.
	ListFalProfiles(context.Context, []string) ([]falmodel.Profile, error)
	SaveFalProfile(context.Context, falmodel.Profile) error
	DeleteFalProfile(context.Context, string) error
}

func falBuiltin(id string) bool {
	return falVideoRegisteredModel(id) || id == falVideoTextEndpoint || id == falVideoImageEndpoint
}

func compileFalProfile(p falmodel.Profile) falVideoProfile {
	o := p.Options
	profile := falVideoProfile{Endpoint: p.Endpoint, Deployment: p.Deployment, Version: p.Version(), ResultPath: strings.Split(p.ResultPath, "."),
		Output: p.Output, PromptField: p.PromptField, ImageField: p.ImageField, ImageAsArray: p.ImageArray, VideoField: p.VideoField,
		ImageOptional: p.ImageOptional, OutputFormats: p.OutputFormats,
		MinPromptChars: p.MinPromptChars, MaxPromptChars: o.MaxPromptChars, FixedFields: p.Fixed, DurationEncoding: p.DurationEncoding,
		Durations: o.Durations, AspectRatios: o.AspectRatios, SendAspect: len(o.AspectRatios) > 0}
	if len(profile.Durations) == 0 {
		profile.Durations = []int{0}
	}
	profile.DefaultDuration = profile.Durations[0]
	if profile.SendAspect {
		profile.DefaultAspectRatio = o.AspectRatios[0]
	}
	// Keep the provider's literal enum for the wire, while group price keys
	// and public resolution names use the gateway's lowercase convention.
	if len(o.Resolutions) == 0 {
		profile.Resolutions = []string{""}
		// Preserve the original auto price and fixed default. Every explicit
		// preset or pixel pair is a separate tier, never an auto fallback.
		if p.Output == "image" && len(o.ImageSizes) > 0 {
			profile.ImageSizes = make(map[string]any, len(o.ImageSizes))
			for _, size := range o.ImageSizes {
				key := strings.ToLower(size)
				profile.Resolutions = append(profile.Resolutions, key)
				if w, h, ok := falmodel.PixelSize(key); ok && !slices.Contains(p.LiteralSizes, size) {
					profile.ImageSizes[key] = map[string]int{"width": w, "height": h}
				} else {
					profile.ImageSizes[key] = size
				}
			}
		}
	} else {
		wire := make(map[string]string, len(o.Resolutions))
		for _, v := range o.Resolutions {
			key := strings.ToLower(v)
			profile.Resolutions = append(profile.Resolutions, key)
			wire[key] = v
		}
		profile.DefaultResolution = profile.Resolutions[0]
		profile.EncodeSpec = func(body map[string]any, spec falVideoSpec) { body["resolution"] = wire[spec.Resolution] }
	}
	return profile
}

func loadFalProfiles(ctx context.Context, source any, endpoints []string) (falVideoRegistry, error) {
	repo, ok := source.(FalProfileRepository)
	if !ok {
		return nil, nil
	}
	profiles, err := repo.ListFalProfiles(ctx, endpoints)
	if err != nil {
		return nil, err
	}
	registry := make(falVideoRegistry, len(profiles))
	for _, p := range profiles {
		if !falBuiltin(p.Endpoint) {
			registry[p.Endpoint] = compileFalProfile(p)
		}
	}
	return registry, nil
}

// Use a per-read snapshot instead of mutating the process-wide built-ins.
// Other workers see configuration changes without a restart or cache invalidation.
func bindFalProfiles(ctx context.Context, source any, accounts []Account, model string) ([]Account, error) {
	// A normal submission only needs the explicitly mapped targets. Avoid
	// reading the entire registry (or querying at all for built-ins).
	var endpoints []string
	for _, a := range accounts {
		if a.Platform != PlatformFal {
			continue
		}
		for public, target := range stringMappingFromRaw(a.Credentials["model_mapping"]) {
			target = strings.TrimSpace(target)
			if (model == "" || public == model) && target != "" && !falBuiltin(target) {
				endpoints = append(endpoints, target)
			}
		}
	}
	if len(endpoints) == 0 {
		return accounts, nil
	}
	profiles, err := loadFalProfiles(ctx, source, dedupeAndSortModelIDs(endpoints))
	if err != nil {
		return nil, err
	}
	if len(profiles) == 0 {
		return accounts, nil
	}
	accounts = slices.Clone(accounts)
	for i := range accounts {
		if accounts[i].Platform == PlatformFal {
			accounts[i].falProfiles = profiles
		}
	}
	return accounts, nil
}

func (s *AccountTestService) projectFalCatalog(ctx context.Context, catalog *UpstreamModelCatalog) (*UpstreamModelCatalog, error) {
	profiles, err := loadFalProfiles(ctx, s.accountRepo, nil)
	if err != nil {
		return nil, newUpstreamModelSyncInternalError("Failed to read fal profiles", err)
	}
	return projectFalCatalogWithProfiles(catalog, profiles), nil
}

type FalProfilePreview struct {
	Profile falmodel.Profile  `json:"profile"`
	Version string            `json:"version"`
	Saved   *falmodel.Options `json:"saved,omitempty"`
}

// Fetch exactly one endpoint on demand. A full catalog sync must not fan out
// to thousands of schema requests or silently enable any new model.
func (s *AccountTestService) inspectFalProfile(ctx context.Context, account *Account, id string) (falmodel.Profile, error) {
	var empty falmodel.Profile
	if s == nil || s.httpUpstream == nil {
		return empty, newUpstreamModelSyncConfigError("Upstream HTTP client is not configured", nil)
	}
	if account == nil || account.Platform != PlatformFal || !falvideo.ValidEndpointID(id) || falBuiltin(id) {
		return empty, infraerrors.BadRequest("INVALID_FAL_ENDPOINT", "Choose a non-builtin fal endpoint")
	}
	ctx, cancel := context.WithTimeout(ctx, falVideoHTTPTimeout)
	defer cancel()
	req, err := buildFalVideoCatalogRequest(ctx, account, "")
	if err != nil {
		return empty, err
	}
	req.URL.RawQuery = url.Values{"endpoint_id": {id}, "expand": {"openapi-3.0"}}.Encode()
	body, err := s.readFalCatalogPage(req, account)
	if err != nil {
		return empty, err
	}
	var page falCatalogPage
	if err := json.Unmarshal(body, &page); err != nil {
		return empty, newUpstreamModelSyncUpstreamError("Invalid fal schema response", err)
	}
	for _, m := range page.Models {
		if m.EndpointID != id || m.Metadata.Status != "active" || m.Metadata.Kind == "training" {
			continue
		}
		p, err := falmodel.Infer(id, m.Metadata.Category, m.OpenAPI)
		if err != nil {
			return empty, infraerrors.BadRequest("UNSUPPORTED_FAL_SCHEMA", err.Error())
		}
		return p, nil
	}
	return empty, infraerrors.BadRequest("INVALID_FAL_ENDPOINT", "No active fal endpoint with this ID")
}

func (s *AccountTestService) PreviewFalProfile(ctx context.Context, account *Account, id string) (*FalProfilePreview, error) {
	p, err := s.inspectFalProfile(ctx, account, id)
	if err != nil {
		return nil, err
	}
	out := &FalProfilePreview{Profile: p, Version: p.Version()}
	repo, ok := s.accountRepo.(FalProfileRepository)
	if !ok {
		return nil, fmt.Errorf("fal profiles unavailable")
	}
	profiles, err := repo.ListFalProfiles(ctx, []string{id})
	if err != nil {
		return nil, err
	}
	for _, saved := range profiles {
		if saved.Endpoint == id {
			out.Saved = &saved.Options
			break
		}
	}
	return out, nil
}

func (s *AccountTestService) SaveFalProfile(ctx context.Context, account *Account, id, version string, options falmodel.Options) error {
	p, err := s.inspectFalProfile(ctx, account, id)
	if err != nil {
		return err
	}
	if version != p.Version() {
		return infraerrors.BadRequest("FAL_SCHEMA_CHANGED", "Reload the changed fal schema")
	}
	if err := p.Apply(options); err != nil {
		return infraerrors.BadRequest("INVALID_FAL_OPTIONS", err.Error())
	}
	repo, ok := s.accountRepo.(FalProfileRepository)
	if !ok {
		return fmt.Errorf("fal profiles unavailable")
	}
	return repo.SaveFalProfile(ctx, p)
}

func (s *AccountTestService) DeleteFalProfile(ctx context.Context, account *Account, id string) error {
	if account == nil || account.Platform != PlatformFal || !falvideo.ValidEndpointID(id) || falBuiltin(id) {
		return infraerrors.BadRequest("INVALID_FAL_ENDPOINT", "Invalid fal endpoint")
	}
	repo, ok := s.accountRepo.(FalProfileRepository)
	if !ok {
		return fmt.Errorf("fal profiles unavailable")
	}
	return repo.DeleteFalProfile(ctx, id)
}
