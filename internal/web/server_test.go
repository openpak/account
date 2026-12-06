package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHealthzAndReadyzDistinguishDBOutage(t *testing.T) {
	s := New(nil, nil, "http://localhost:20000", "http://localhost:20010")

	// Healthy DB check: both /healthz and /readyz return 200.
	s.readyCheck = func(ctx context.Context) error { return nil }
	recH := httptest.NewRecorder()
	s.ServeHTTP(recH, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if recH.Code != http.StatusOK {
		t.Fatalf("/healthz healthy: got %d, want 200", recH.Code)
	}
	recR := httptest.NewRecorder()
	s.ServeHTTP(recR, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recR.Code != http.StatusOK {
		t.Fatalf("/readyz healthy: got %d, want 200", recR.Code)
	}

	// Failing DB check: /healthz stays 200 (process-up), /readyz flips to 503.
	s.readyCheck = func(ctx context.Context) error { return errors.New("db down") }
	recH2 := httptest.NewRecorder()
	s.ServeHTTP(recH2, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if recH2.Code != http.StatusOK {
		t.Fatalf("/healthz during DB outage: got %d, want 200", recH2.Code)
	}
	recR2 := httptest.NewRecorder()
	s.ServeHTTP(recR2, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recR2.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz during DB outage: got %d, want 503", recR2.Code)
	}
	if !strings.Contains(recR2.Body.String(), `"unavailable"`) {
		t.Fatalf("/readyz failure body = %q, want unavailable status", recR2.Body.String())
	}
}
