package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type recaptchaVerifierStub struct {
	response *RecaptchaVerifyResponse
	err      error
	calls    int
	secret   string
	token    string
	remoteIP string
}

func (s *recaptchaVerifierStub) VerifyToken(_ context.Context, _ string, secretKey, token, remoteIP string) (*RecaptchaVerifyResponse, error) {
	s.calls++
	s.secret = secretKey
	s.token = token
	s.remoteIP = remoteIP
	return s.response, s.err
}

func TestRecaptchaServiceVerifyToken(t *testing.T) {
	tests := []struct {
		name        string
		secret      string
		token       string
		response    *RecaptchaVerifyResponse
		verifierErr error
		wantErr     error
	}{
		{name: "success", secret: "secret", token: "token", response: &RecaptchaVerifyResponse{Success: true}},
		{name: "empty token", secret: "secret", wantErr: ErrRecaptchaVerificationFailed},
		{name: "empty secret", token: "token", wantErr: ErrRecaptchaNotConfigured},
		{name: "google rejects token", secret: "secret", token: "token", response: &RecaptchaVerifyResponse{Success: false}, wantErr: ErrRecaptchaVerificationFailed},
		{name: "transport error", secret: "secret", token: "token", verifierErr: errors.New("network unavailable")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			verifier := &recaptchaVerifierStub{response: tt.response, err: tt.verifierErr}
			service := NewRecaptchaService(verifier)

			err := service.VerifyToken(context.Background(), tt.secret, tt.token, "203.0.113.10")
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else if tt.verifierErr != nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tt.secret != "" && tt.token != "" {
				require.Equal(t, 1, verifier.calls)
			}
		})
	}
}

func TestNormalizeRecaptchaDomain(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
		valid bool
	}{
		{name: "default empty", input: "", want: DefaultRecaptchaDomain, valid: true},
		{name: "google hostname", input: "www.google.com", want: DefaultRecaptchaDomain, valid: true},
		{name: "recaptcha net origin", input: "https://www.recaptcha.net/", want: RecaptchaNetDomain, valid: true},
		{name: "unsupported host", input: "captcha.example.com", valid: false},
		{name: "path injection", input: "www.recaptcha.net/other", valid: false},
		{name: "unsupported scheme", input: "ftp://www.recaptcha.net", valid: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, valid := NormalizeRecaptchaDomain(tt.input)
			require.Equal(t, tt.valid, valid)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestRecaptchaServiceValidateSecretKey(t *testing.T) {
	tests := []struct {
		name        string
		response    *RecaptchaVerifyResponse
		verifierErr error
		wantErr     error
	}{
		{name: "valid secret", response: &RecaptchaVerifyResponse{Success: false, ErrorCodes: []string{"invalid-input-response"}}},
		{name: "invalid secret", response: &RecaptchaVerifyResponse{Success: false, ErrorCodes: []string{"invalid-input-secret"}}, wantErr: ErrRecaptchaInvalidSecretKey},
		{name: "nil response", wantErr: ErrRecaptchaInvalidSecretKey},
		{name: "transport error", verifierErr: errors.New("network unavailable")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			verifier := &recaptchaVerifierStub{response: tt.response, err: tt.verifierErr}
			err := NewRecaptchaService(verifier).ValidateSecretKey(context.Background(), "secret")
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else if tt.verifierErr != nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 1, verifier.calls)
			require.Equal(t, "test-validation", verifier.token)
			require.Empty(t, verifier.remoteIP)
		})
	}
}
