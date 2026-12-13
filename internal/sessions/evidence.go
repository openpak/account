package sessions

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"
)

// TitleActivity counts completed Switch presence sessions, not connection attempts.
type TitleActivity struct {
	TitleID                      string
	Closed, Online, ActiveOnline int
}

func (s *Service) TitleActivity(ctx context.Context) ([]TitleActivity, error) {
	rows, err := s.pool.Query(ctx, `WITH activity AS (
 SELECT upper(title_id) AS title, true AS closed, online_seconds>0 AS online
 FROM play_sessions WHERE namespace='switch' AND ended_at>=now()-interval '24 hours' AND ended_at<now()
 UNION ALL
 SELECT upper(title_id),false,true FROM adapter_sessions
 WHERE namespace='switch' AND NOT idle AND online_since IS NOT NULL AND expires_at>now()
 )
 SELECT title,count(*) FILTER(WHERE closed),count(*) FILTER(WHERE closed AND online),
 count(*) FILTER(WHERE NOT closed) FROM activity WHERE title ~ '^[0-9A-F]{16}$' GROUP BY title ORDER BY title`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TitleActivity{}
	for rows.Next() {
		var t TitleActivity
		if err := rows.Scan(&t.TitleID, &t.Closed, &t.Online, &t.ActiveOnline); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Send a scoped credential over the private HTTP link, never the core RPC key.
func (s *Service) ActivityHandler(key string) http.Handler {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte("openpak/title-activity/v1"))
	want := []byte(hex.EncodeToString(mac.Sum(nil)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if len(key) < 32 || !hmac.Equal([]byte(r.Header.Get("X-Activity-Key")), want) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		activity, err := s.TitleActivity(ctx)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(activity)
	})
}
