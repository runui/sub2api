package service

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

var (
	ErrRecaptchaVerificationFailed = infraerrors.BadRequest("RECAPTCHA_VERIFICATION_FAILED", "reCAPTCHA verification failed")
	ErrRecaptchaNotConfigured      = infraerrors.ServiceUnavailable("RECAPTCHA_NOT_CONFIGURED", "reCAPTCHA not configured")
	ErrRecaptchaInvalidSecretKey   = infraerrors.BadRequest("RECAPTCHA_INVALID_SECRET_KEY", "invalid reCAPTCHA secret key")
)

const (
	// DefaultRecaptchaDomain preserves the endpoint used by existing configurations.
	DefaultRecaptchaDomain = "www.google.com"
	RecaptchaNetDomain     = "www.recaptcha.net"
)

// NormalizeRecaptchaDomain accepts a hostname or an HTTP(S) origin and returns
// one of Google's two supported reCAPTCHA origins. Keeping this allowlist here
// prevents an administrator setting from turning the server-side verifier into
// a request proxy for an arbitrary host.
func NormalizeRecaptchaDomain(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return DefaultRecaptchaDomain, true
	}

	parseValue := value
	if !strings.Contains(parseValue, "://") {
		parseValue = "https://" + parseValue
	}
	parsed, err := url.Parse(parseValue)
	if err != nil || parsed.User != nil || parsed.Port() != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", false
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return "", false
	}

	switch strings.ToLower(parsed.Hostname()) {
	case DefaultRecaptchaDomain:
		return DefaultRecaptchaDomain, true
	case RecaptchaNetDomain:
		return RecaptchaNetDomain, true
	default:
		return "", false
	}
}

// RecaptchaVerifier is the server-side port for Google's siteverify endpoint.
type RecaptchaVerifier interface {
	VerifyToken(ctx context.Context, domain, secretKey, token, remoteIP string) (*RecaptchaVerifyResponse, error)
}

// RecaptchaVerifyResponse contains the fields used by the v2 siteverify API.
type RecaptchaVerifyResponse struct {
	Success     bool     `json:"success"`
	ChallengeTS string   `json:"challenge_ts"`
	Hostname    string   `json:"hostname"`
	ErrorCodes  []string `json:"error-codes"`
}

// RecaptchaService validates Google reCAPTCHA v2 tokens using the current
// administrator-managed secret key.
type RecaptchaService struct {
	verifier RecaptchaVerifier
}

func NewRecaptchaService(verifier RecaptchaVerifier) *RecaptchaService {
	return &RecaptchaService{verifier: verifier}
}

func (s *RecaptchaService) VerifyToken(ctx context.Context, secretKey, token, remoteIP string) error {
	return s.VerifyTokenWithDomain(ctx, DefaultRecaptchaDomain, secretKey, token, remoteIP)
}

func (s *RecaptchaService) VerifyTokenWithDomain(ctx context.Context, domain, secretKey, token, remoteIP string) error {
	if strings.TrimSpace(secretKey) == "" || s == nil || s.verifier == nil {
		return ErrRecaptchaNotConfigured
	}
	if strings.TrimSpace(token) == "" {
		return ErrRecaptchaVerificationFailed
	}
	normalizedDomain, ok := NormalizeRecaptchaDomain(domain)
	if !ok {
		return ErrRecaptchaNotConfigured
	}

	result, err := s.verifier.VerifyToken(ctx, normalizedDomain, secretKey, token, remoteIP)
	if err != nil {
		return fmt.Errorf("verify reCAPTCHA token: %w", err)
	}
	if result == nil || !result.Success {
		return ErrRecaptchaVerificationFailed
	}
	return nil
}

// ValidateSecretKey sends a deliberately invalid response token. Google still
// reports invalid-input-secret for a bad secret, which lets the admin UI reject
// a broken configuration before it becomes active.
func (s *RecaptchaService) ValidateSecretKey(ctx context.Context, secretKey string) error {
	return s.ValidateSecretKeyWithDomain(ctx, DefaultRecaptchaDomain, secretKey)
}

func (s *RecaptchaService) ValidateSecretKeyWithDomain(ctx context.Context, domain, secretKey string) error {
	if strings.TrimSpace(secretKey) == "" || s == nil || s.verifier == nil {
		return ErrRecaptchaNotConfigured
	}
	normalizedDomain, ok := NormalizeRecaptchaDomain(domain)
	if !ok {
		return ErrRecaptchaNotConfigured
	}
	result, err := s.verifier.VerifyToken(ctx, normalizedDomain, secretKey, "test-validation", "")
	if err != nil {
		return fmt.Errorf("validate reCAPTCHA secret key: %w", err)
	}
	if result == nil {
		return ErrRecaptchaInvalidSecretKey
	}
	for _, code := range result.ErrorCodes {
		if code == "invalid-input-secret" {
			return ErrRecaptchaInvalidSecretKey
		}
	}
	return nil
}
