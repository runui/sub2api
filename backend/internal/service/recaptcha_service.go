package service

import (
	"context"
	"fmt"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

var (
	ErrRecaptchaVerificationFailed = infraerrors.BadRequest("RECAPTCHA_VERIFICATION_FAILED", "reCAPTCHA verification failed")
	ErrRecaptchaNotConfigured      = infraerrors.ServiceUnavailable("RECAPTCHA_NOT_CONFIGURED", "reCAPTCHA not configured")
	ErrRecaptchaInvalidSecretKey   = infraerrors.BadRequest("RECAPTCHA_INVALID_SECRET_KEY", "invalid reCAPTCHA secret key")
)

// RecaptchaVerifier is the server-side port for Google's siteverify endpoint.
type RecaptchaVerifier interface {
	VerifyToken(ctx context.Context, secretKey, token, remoteIP string) (*RecaptchaVerifyResponse, error)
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
	if strings.TrimSpace(secretKey) == "" || s == nil || s.verifier == nil {
		return ErrRecaptchaNotConfigured
	}
	if strings.TrimSpace(token) == "" {
		return ErrRecaptchaVerificationFailed
	}

	result, err := s.verifier.VerifyToken(ctx, secretKey, token, remoteIP)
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
	if strings.TrimSpace(secretKey) == "" || s == nil || s.verifier == nil {
		return ErrRecaptchaNotConfigured
	}
	result, err := s.verifier.VerifyToken(ctx, secretKey, "test-validation", "")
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
