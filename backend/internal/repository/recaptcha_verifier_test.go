package repository

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestRecaptchaVerifierVerifyToken(t *testing.T) {
	verifier, ok := NewRecaptchaVerifier().(*recaptchaVerifier)
	require.True(t, ok)

	var received url.Values
	verifier.verifyURL = "http://in-process/recaptcha"
	verifier.httpClient = &http.Client{Transport: newInProcessTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		received, err = url.ParseQuery(string(body))
		require.NoError(t, err)
		require.Equal(t, "application/x-www-form-urlencoded", r.Header.Get("Content-Type"))
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(service.RecaptchaVerifyResponse{
			Success:     true,
			ChallengeTS: "2026-12-21T00:00:00Z",
			Hostname:    "example.com",
		}))
	}), nil)}

	response, err := verifier.VerifyToken(context.Background(), "www.google.com", "secret", "token", "203.0.113.10")
	require.NoError(t, err)
	require.True(t, response.Success)
	require.Equal(t, "secret", received.Get("secret"))
	require.Equal(t, "token", received.Get("response"))
	require.Equal(t, "203.0.113.10", received.Get("remoteip"))
}

func TestRecaptchaVerifierVerifyTokenOmitsEmptyRemoteIP(t *testing.T) {
	verifier, ok := NewRecaptchaVerifier().(*recaptchaVerifier)
	require.True(t, ok)

	var received url.Values
	verifier.verifyURL = "http://in-process/recaptcha"
	verifier.httpClient = &http.Client{Transport: newInProcessTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		received, err = url.ParseQuery(string(body))
		require.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true}`)
	}), nil)}

	_, err := verifier.VerifyToken(context.Background(), "www.google.com", "secret", "token", "")
	require.NoError(t, err)
	require.Empty(t, received.Get("remoteip"))
}

func TestRecaptchaVerifierUsesConfiguredDomain(t *testing.T) {
	verifier, ok := NewRecaptchaVerifier().(*recaptchaVerifier)
	require.True(t, ok)

	var requestURL string
	verifier.httpClient = &http.Client{Transport: newInProcessTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestURL = r.URL.String()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true}`)
	}), nil)}

	_, err := verifier.VerifyToken(context.Background(), "www.recaptcha.net", "secret", "token", "")
	require.NoError(t, err)
	require.Equal(t, "https://www.recaptcha.net/recaptcha/api/siteverify", requestURL)
}
