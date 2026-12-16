package sessions

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

const activeSessionsScope = "openpak/active-sessions/v1"

// ActiveSession describes one unexpired console or emulator adapter session
// for internal staff lobby inspection.
type ActiveSession struct {
	AccountID string `json:"account_id"`
	Handle    string `json:"handle,omitempty"`
	Namespace string `json:"namespace"`
	TitleID   string `json:"title_id,omitempty"`
	Client    string `json:"client,omitempty"`
	OS        string `json:"os,omitempty"`
	NodeID    string `json:"node_id,omitempty"`
	Idle      bool   `json:"idle,omitempty"`
	SinceUnix int64  `json:"since_unix,omitempty"`
}

// ActiveSessions returns unexpired sessions for active accounts, up to 500 rows.
func (s *Service) ActiveSessions(ctx context.Context) ([]ActiveSession, error) {
	if s.pool == nil {
		return nil, errors.New("sessions: store not configured")
	}
	rows, err := s.pool.Query(ctx, `SELECT s.account_id, COALESCE(a.handle, ''), s.namespace, s.title_id, s.client, s.os, s.node_id, s.idle, extract(epoch FROM s.created_at)::bigint
		FROM adapter_sessions s
		JOIN accounts a ON a.id = s.account_id
		WHERE s.expires_at > now() AND a.status = 'active'
		ORDER BY s.namespace, (s.title_id <> '') DESC, s.title_id, lower(COALESCE(a.handle, '')), s.created_at DESC
		LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ActiveSession{}
	for rows.Next() {
		var row ActiveSession
		if err := rows.Scan(
			&row.AccountID,
			&row.Handle,
			&row.Namespace,
			&row.TitleID,
			&row.Client,
			&row.OS,
			&row.NodeID,
			&row.Idle,
			&row.SinceUnix,
		); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// ActiveSessionsHandler serves live adapter sessions authenticated with a
// scoped HMAC key derived from ACCOUNT_INTERNAL_KEY.
func (s *Service) ActiveSessionsHandler(key string) http.Handler {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(activeSessionsScope))
	want := []byte(hex.EncodeToString(mac.Sum(nil)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if len(key) < 32 || !hmac.Equal([]byte(r.Header.Get("X-Active-Sessions-Key")), want) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		rows, err := s.ActiveSessions(ctx)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rows)
	})
}
