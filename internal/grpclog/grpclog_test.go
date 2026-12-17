package grpclog

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestUnaryLogsCodeNoPayload(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	_, err := Unary(context.Background(), "secret-req", &grpc.UnaryServerInfo{FullMethod: "/a.B/C"},
		func(context.Context, any) (any, error) { return nil, status.Error(codes.NotFound, "secret-msg") })
	if err == nil {
		t.Fatal("want error")
	}
	out := buf.String()
	for _, want := range []string{"method=/a.B/C", "code=NotFound", "ms="} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	if strings.Contains(out, "secret") {
		t.Errorf("leaked: %q", out)
	}
	_, _ = Unary(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/grpc.health.v1.Health/Check"},
		func(context.Context, any) (any, error) { return nil, errors.New("x") })
	if strings.Contains(buf.String(), "health") {
		t.Error("health logged")
	}
}

func TestPollIsCountedNotLogged(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	before := pollCount.Load()
	ok := func(context.Context, any) (any, error) { return nil, nil }
	_, _ = Unary(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/a.Events/PollEvents"}, ok)
	if buf.Len() != 0 || pollCount.Load() != before+1 {
		t.Fatalf("poll logged or not counted: %q", buf.String())
	}
	_, _ = Unary(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/a.Events/PollEvents"},
		func(context.Context, any) (any, error) { return nil, status.Error(codes.Internal, "x") })
	if !strings.Contains(buf.String(), "code=Internal") {
		t.Fatalf("failing poll not logged: %q", buf.String())
	}
}

func TestReadsKeepErrors(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	for m, c := range readCounts {
		info := &grpc.UnaryServerInfo{FullMethod: m}
		before := c.Load()
		buf.Reset()
		_, _ = Unary(context.Background(), nil, info, func(context.Context, any) (any, error) { return nil, nil })
		if buf.Len() != 0 || c.Load() != before+1 {
			t.Errorf("not counted: %s", m)
		}
		_, _ = Unary(context.Background(), nil, info, func(context.Context, any) (any, error) { return nil, status.Error(codes.Internal, "x") })
		if !strings.Contains(buf.String(), "code=Internal") {
			t.Errorf("missing failure: %s", m)
		}
	}
	// GetMii NotFound is an expected miss and should also be summarized rather than logged per call.
	miiInfo := &grpc.UnaryServerInfo{FullMethod: getMiiMethod}
	beforeMii := readCounts[getMiiMethod].Load()
	buf.Reset()
	_, _ = Unary(context.Background(), nil, miiInfo, func(context.Context, any) (any, error) { return nil, status.Error(codes.NotFound, "none") })
	if buf.Len() != 0 || readCounts[getMiiMethod].Load() != beforeMii+1 {
		t.Errorf("GetMii NotFound should be counted, got %q", buf.String())
	}
}

func TestHeartbeatNotFoundSpikeDetector(t *testing.T) {
	tr := newSpikeTracker(time.Minute, 20)
	base := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)

	// 19 hits within window: below threshold, 0 emissions.
	for i := range 19 {
		if tr.record(base.Add(time.Duration(i) * time.Second)) {
			t.Fatalf("unexpected trigger at hit %d", i+1)
		}
	}
	// 20th hit crosses threshold: 1 emission.
	if !tr.record(base.Add(19 * time.Second)) {
		t.Fatal("expected trigger on 20th hit")
	}
	// Additional 30 hits in same window: must NOT emit per heartbeat.
	for i := range 30 {
		if tr.record(base.Add(time.Duration(20+i) * time.Second)) {
			t.Fatalf("unexpected repeat trigger during cooldown at +%ds", 20+i)
		}
	}
	// After quiet period > window, tracker re-arms and needs a fresh threshold crossing.
	afterQuiet := base.Add(3 * time.Minute)
	for i := range 19 {
		if tr.record(afterQuiet.Add(time.Duration(i) * time.Second)) {
			t.Fatalf("unexpected early trigger after recovery at hit %d", i+1)
		}
	}
	if !tr.record(afterQuiet.Add(19 * time.Second)) {
		t.Fatal("expected trigger on second threshold crossing after recovery")
	}
}

func TestUnaryEmitsHeartbeatSpikeAnomalyOnThresholdCrossing(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)

	origTracker := heartbeatNotFoundSpike
	heartbeatNotFoundSpike = newSpikeTracker(time.Minute, 20)
	defer func() { heartbeatNotFoundSpike = origTracker }()

	info := &grpc.UnaryServerInfo{FullMethod: heartbeatMethod}
	// Non-NotFound errors must not trigger the NotFound spike anomaly.
	for range 25 {
		_, _ = Unary(context.Background(), nil, info, func(context.Context, any) (any, error) {
			return nil, status.Error(codes.Internal, "db")
		})
	}
	if strings.Contains(buf.String(), "account_heartbeat_not_found_spike") {
		t.Fatalf("non-NotFound errors triggered NotFound spike: %q", buf.String())
	}

	buf.Reset()
	for range 30 {
		_, _ = Unary(context.Background(), nil, info, func(context.Context, any) (any, error) {
			return nil, status.Error(codes.NotFound, "expired")
		})
	}
	const want = `msg="[ANOMALY] code=account_heartbeat_not_found_spike sev=warn audience=admin"`
	if got := strings.Count(buf.String(), want); got != 1 {
		t.Fatalf("expected exactly 1 spike anomaly across 30 NotFound heartbeats, got %d in:\n%s", got, buf.String())
	}
}
