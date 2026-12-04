package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBearerAuthHandler_HealthExempt pins the P0-5 fix: the image
// HEALTHCHECK and platform probes carry no credential, so exactly /health
// must answer without the Bearer token while /metrics and the registry
// endpoints stay behind the gate.
func TestBearerAuthHandler_HealthExempt(t *testing.T) {
	const token = "admin-http-token-0123456789"
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"status":"ok"}`)) })
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("metrics")) })
	handler := bearerAuthHandler(token, mux)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	require.Equal(t, http.StatusOK, rec.Code, "/health must answer without a credential")

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/", nil))
	require.Equal(t, http.StatusUnauthorized, rec.Code, "only the exact /health path is exempt")

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/registry/v1/services", nil))
	require.Equal(t, http.StatusUnauthorized, rec.Code, "registry reads stay behind the bearer gate")

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusUnauthorized, rec.Code, "/metrics stays behind the bearer gate")

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "the correct token still passes the gate")
}
