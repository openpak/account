// Package grpclog writes one slog line per gRPC unary call: method, code and
// duration. It never logs requests, responses, metadata or error messages.
//
// Account-specific high-volume reads are summarized separately from event polls.
package grpclog

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	heartbeatMethod         = "/openpak.account.v1.Sessions/Heartbeat"
	heartbeatSpikeWindow    = time.Minute
	heartbeatSpikeThreshold = 20
)

type spikeTracker struct {
	mu        sync.Mutex
	window    time.Duration
	threshold int
	hits      []time.Time
	armed     bool
	lastEmit  time.Time
}

func newSpikeTracker(window time.Duration, threshold int) *spikeTracker {
	return &spikeTracker{window: window, threshold: threshold, armed: true}
}

// record adds one event at now and returns true only on a threshold crossing
// (or at most once per window while sustained above threshold), never per hit.
func (t *spikeTracker) record(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	cutoff := now.Add(-t.window)
	keep := 0
	for _, ts := range t.hits {
		if !ts.Before(cutoff) {
			t.hits[keep] = ts
			keep++
		}
	}
	t.hits = t.hits[:keep]
	if len(t.hits) < max(1, t.threshold/2) {
		t.armed = true
	}
	t.hits = append(t.hits, now)
	if len(t.hits) >= t.threshold && (t.armed || now.Sub(t.lastEmit) >= t.window) {
		t.armed = false
		t.lastEmit = now
		return true
	}
	return false
}

var heartbeatNotFoundSpike = newSpikeTracker(heartbeatSpikeWindow, heartbeatSpikeThreshold)

// Constant polls (the adapters' event poll fires several times a second) are counted and
// summarised once a minute instead of logged per call; a failing poll still logs.
var readCounts = map[string]*atomic.Int64{
	"/openpak.account.v1.Links/GetLinkBySubject":       {},
	"/openpak.account.v1.Links/GetActiveLinkByAccount": {},
	"/openpak.account.v1.Identity/GetAccount":          {},
	"/openpak.account.v1.Identity/ListAccounts":        {},
	"/openpak.account.v1.Mii/GetMii":                   {},
	"/openpak.account.v1.Sessions/GetPlayHistory":      {},
	"/openpak.account.v1.Sessions/Heartbeat":           {},
	"/openpak.account.v1.Sessions/GetPlayerCounts":     {},
	"/openpak.account.v1.Sessions/GetPresence":         {},
	"/openpak.account.v1.Social/GetRelationship":       {},
	"/openpak.account.v1.Social/ListFriends":           {},
	"/openpak.account.v1.Social/ListIncomingRequests":  {},
	"/openpak.account.v1.Social/ListOutgoingRequests":  {},
}

const getMiiMethod = "/openpak.account.v1.Mii/GetMii"

var (
	pollCount atomic.Int64
	pollOnce  sync.Once
)

func isPoll(method string) bool { return strings.HasSuffix(method, "/PollEvents") }

func summarise() {
	for range time.Tick(time.Minute) {
		for method, c := range readCounts {
			if n := c.Swap(0); n > 0 {
				slog.Info("grpc read summary", "method", method, "calls", n, "window_s", 60)
			}
		}
		if n := pollCount.Swap(0); n > 0 {
			slog.Info("grpc poll summary", "method", "PollEvents", "calls", n, "window_s", 60)
		}
	}
}

// Unary is a grpc.UnaryServerInterceptor; put it first in the chain.
func Unary(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	if strings.HasPrefix(info.FullMethod, "/grpc.health.") {
		return h(ctx, req)
	}
	start := time.Now()
	resp, err := h(ctx, req)
	code := status.Code(err)
	if c := readCounts[info.FullMethod]; c != nil && time.Since(start) < time.Second &&
		(err == nil || (code == codes.NotFound && info.FullMethod == getMiiMethod)) {
		pollOnce.Do(func() { go summarise() })
		c.Add(1)
		return resp, err
	}
	if err == nil && isPoll(info.FullMethod) {
		pollOnce.Do(func() { go summarise() })
		pollCount.Add(1)
		return resp, err
	}
	slog.Info("grpc", "method", info.FullMethod, "code", code.String(),
		"ms", time.Since(start).Milliseconds())
	if info.FullMethod == heartbeatMethod && code == codes.NotFound && heartbeatNotFoundSpike.record(time.Now()) {
		slog.Warn("[ANOMALY] code=account_heartbeat_not_found_spike sev=warn audience=admin")
	}
	return resp, err
}
