package sessions

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"
)

func scopedKeyHex(key, scope string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(scope))
	return hex.EncodeToString(mac.Sum(nil))
}

func TestActiveSessionsHandlerAuth(t *testing.T) {
	validKey := "0123456789abcdef0123456789abcdef"
	shortKey := "too-short-secret-key"

	h := New(nil).ActiveSessionsHandler(validKey)
	for _, tc := range []struct {
		name   string
		header string
		want   int
	}{
		{name: "missing header", header: "", want: http.StatusUnauthorized},
		{name: "wrong header", header: "deadbeef", want: http.StatusUnauthorized},
		{name: "title-activity scope rejected", header: scopedKeyHex(validKey, "openpak/title-activity/v1"), want: http.StatusUnauthorized},
		{name: "valid active-sessions scope accepted", header: scopedKeyHex(validKey, activeSessionsScope), want: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/internal/v1/active-sessions", nil)
			if tc.header != "" {
				req.Header.Set("X-Active-Sessions-Key", tc.header)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
				t.Fatalf("Cache-Control = %q, want %q", cc, "private, no-store")
			}
		})
	}

	hShort := New(nil).ActiveSessionsHandler(shortKey)
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/active-sessions", nil)
	req.Header.Set("X-Active-Sessions-Key", scopedKeyHex(shortKey, activeSessionsScope))
	rec := httptest.NewRecorder()
	hShort.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("short key status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}
