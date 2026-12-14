package grpclog

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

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
}
