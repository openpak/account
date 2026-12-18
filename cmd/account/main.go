// OpenPak account core: console-agnostic identity service (PRD M1).
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"

	"openpak/account/internal/config"
	"openpak/account/internal/events"
	"openpak/account/internal/federation"
	"openpak/account/internal/grpcapi"
	"openpak/account/internal/grpclog"
	"openpak/account/internal/httplog"
	"openpak/account/internal/identity"
	"openpak/account/internal/invitations"
	"openpak/account/internal/links"
	"openpak/account/internal/mailer"
	"openpak/account/internal/media"
	"openpak/account/internal/mii"
	"openpak/account/internal/moderation"
	"openpak/account/internal/sessions"
	"openpak/account/internal/social"
	"openpak/account/internal/storage"
	"openpak/account/internal/web"
	accountv1 "openpak/account/proto/openpak/account/v1"
)

// sessionRefResolver adapts sessions.Service to invitations.Resolver.
type sessionRefResolver struct{ s *sessions.Service }

func (r sessionRefResolver) Resolve(ctx context.Context, accountID, titleID string) (*invitations.SessionRef, error) {
	sess, err := r.s.Resolve(ctx, accountID, titleID)
	if err != nil {
		return nil, err
	}
	return &invitations.SessionRef{ID: sess.ID, Namespace: sess.Namespace}, nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := storage.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer closeStore(pool.Close)
	if err := storage.Migrate(ctx, pool); err != nil {
		return err
	}

	sessionTTL, err := time.ParseDuration(cfg.SessionTTL)
	if err != nil {
		return errors.New("invalid ACCOUNT_SESSION_TTL: " + err.Error())
	}
	evSvc := events.New(pool)
	ident := identity.New(pool, cfg.SessionSecret, sessionTTL, evSvc)
	if cfg.TOTPKey != "" {
		ident.SetTOTPKey(cfg.TOTPKey)
	}
	if cfg.NewSessionSecret != "" {
		ident.SetNewPepper(cfg.NewSessionSecret)
		if st, err := ident.PepperStats(ctx); err == nil {
			log.Printf("account: pepper cutover: accounts on the old pepper %d, on the new %d; adapter credentials old %d, new %d", st.Accounts[0], st.Accounts[1], st.AdapterCredentials[0], st.AdapterCredentials[1])
		}
	}
	grace, err := time.ParseDuration(cfg.DeletionGrace)
	if err != nil || grace <= 0 {
		return errors.New("invalid ACCOUNT_DELETION_GRACE: want a positive duration such as 720h")
	}
	ident.SetDeletionGrace(grace)
	if cfg.OfficialAccountID != "" {
		if err := ident.SetOfficial(ctx, cfg.OfficialAccountID, true); err != nil {
			if errors.Is(err, identity.ErrNotFound) {
				log.Printf("account: ACCOUNT_OFFICIAL_ACCOUNT_ID=%s not found (skipping mark)", cfg.OfficialAccountID)
			} else {
				return fmt.Errorf("mark official account: %w", err)
			}
		}
	}
	lnks := links.New(pool, evSvc)
	socSvc := social.New(pool, evSvc)
	if n, err := socSvc.BackfillOfficialFriends(ctx); err != nil {
		return err
	} else if n > 0 {
		log.Printf("account: official friends backfill linked %d account(s)", n)
	}
	sessSvc := sessions.New(pool)
	// Presence reaches friends as events: a session beginning or ending tells the networks where
	// the person's friends are online (events.PresenceChanged); a lease that lapses is found by
	// diffing who is live every few seconds.
	sessSvc.OnChange = func(accountID string) {
		go func() {
			c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := evSvc.PresenceChanged(c, accountID); err != nil {
				log.Printf("presence fan-out: %v", err)
			}
		}()
	}
	// Idle reaper (card #142): a lease renewing proves the console is on, not that anyone is playing.
	idleTimeout := sessions.DefaultIdleTimeout
	if v := os.Getenv("ACCOUNT_SESSION_IDLE_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Hour {
			log.Fatalf("ACCOUNT_SESSION_IDLE_TIMEOUT must be a duration of at least 1h, got %q", v)
		}
		idleTimeout = d
	}
	go func() {
		for {
			c, cancel := context.WithTimeout(ctx, 30*time.Second)
			n, err := sessSvc.ReapIdle(c, idleTimeout)
			cancel()
			if err != nil {
				log.Printf("idle reaper: %v", err)
			} else if n > 0 {
				log.Printf("idle reaper: closed %d session(s) with no sign of play for %s", n, idleTimeout)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Minute):
			}
		}
	}()
	go func() {
		var prev map[string]bool
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			c, cancel := context.WithTimeout(ctx, 5*time.Second)
			live, err := sessSvc.LiveAccounts(c)
			cancel()
			if err != nil {
				continue
			}
			for id := range prev {
				if !live[id] {
					sessSvc.OnChange(id)
				}
			}
			prev = live
		}
	}()
	invSvc := invitations.New(pool, socSvc, sessionRefResolver{sessSvc}, evSvc)

	// Outbound email. Production REQUIRES SMTP configuration: registration
	// and recovery are undeliverable without it (review follow-up P1 #1).
	var m *mailer.Mailer
	if os.Getenv("ACCOUNT_SMTP_HOST") != "" {
		port := 587
		if v := os.Getenv("ACCOUNT_SMTP_PORT"); v != "" {
			if _, err := fmt.Sscanf(v, "%d", &port); err != nil {
				return errors.New("invalid ACCOUNT_SMTP_PORT")
			}
		}
		m = mailer.New(mailer.Config{
			Host: os.Getenv("ACCOUNT_SMTP_HOST"), Port: port,
			Username: os.Getenv("ACCOUNT_SMTP_USERNAME"), Password: os.Getenv("ACCOUNT_SMTP_PASSWORD"),
			From: os.Getenv("ACCOUNT_SMTP_FROM"), NoTLSForLocalhost: cfg.Environment == "development",
		})
	} else if cfg.Environment == "production" {
		return errors.New("ACCOUNT_SMTP_HOST is required when ACCOUNT_ENVIRONMENT=production")
	}
	internalKey := os.Getenv("ACCOUNT_INTERNAL_KEY")
	if len(internalKey) < 32 {
		return errors.New("ACCOUNT_INTERNAL_KEY must be set (>=32 bytes); internal RPCs fail closed")
	}
	fedReq, err := federation.RequirementsFromEnv()
	if err != nil {
		return err
	}
	fedSvc := federation.New(pool, internalKey).WithRequirements(fedReq)
	grpcSrv := grpc.NewServer(grpc.ChainUnaryInterceptor(grpclog.Unary, grpcapi.Interceptor(fedSvc)))
	apiSrv := grpcapi.New(ident, lnks, evSvc, socSvc, sessSvc, invSvc, grpcapi.Options{Mailer: m, BaseURL: os.Getenv("ACCOUNT_PUBLIC_BASE_URL"), SiteBaseURL: os.Getenv("ACCOUNT_EMAIL_LINK_BASE"), Federation: fedSvc, Moderation: moderation.New(pool), Media: media.New(pool), Mii: mii.New(pool)})
	accountv1.RegisterIdentityServer(grpcSrv, apiSrv)
	accountv1.RegisterLinksServer(grpcSrv, apiSrv)
	accountv1.RegisterEventsServer(grpcSrv, apiSrv)
	accountv1.RegisterRegistrationServer(grpcSrv, apiSrv)
	accountv1.RegisterSocialServer(grpcSrv, apiSrv)
	accountv1.RegisterSessionsServer(grpcSrv, apiSrv)
	accountv1.RegisterInvitationsServer(grpcSrv, apiSrv)
	accountv1.RegisterFederationServer(grpcSrv, apiSrv)
	accountv1.RegisterModerationServer(grpcSrv, apiSrv)
	accountv1.RegisterMediaServer(grpcSrv, apiSrv)
	accountv1.RegisterMiiServer(grpcSrv, apiSrv)
	healthSrv := health.NewServer()
	healthSrv.SetServingStatus("account", healthv1.HealthCheckResponse_SERVING)
	healthv1.RegisterHealthServer(grpcSrv, healthSrv)

	grpcListener, err := net.Listen("tcp", cfg.GRPCListenAddr)
	if err != nil {
		return err
	}

	errCh := make(chan error, 2)
	go func() { errCh <- grpcSrv.Serve(grpcListener) }()
	// Game servers at home read the routing table with their own read-only
	// key (ACCOUNT_ROUTING_KEY), never the internal key. Unset: refused.
	httpMux := http.NewServeMux()
	httpMux.Handle("GET /internal/v1/title-activity", sessSvc.ActivityHandler(internalKey))
	httpMux.Handle("GET /internal/v1/active-sessions", sessSvc.ActiveSessionsHandler(internalKey))
	httpMux.Handle("/internal/v1/routing", federation.RoutingHandler(fedSvc, os.Getenv("ACCOUNT_ROUTING_KEY")))
	httpMux.Handle("/internal/v1/routing/", federation.RoutingHandler(fedSvc, os.Getenv("ACCOUNT_ROUTING_KEY")))
	httpMux.Handle("/", web.New(ident, m, os.Getenv("ACCOUNT_PUBLIC_BASE_URL"), os.Getenv("ACCOUNT_EMAIL_LINK_BASE")))
	httpSrv := &http.Server{
		Addr:              cfg.HTTPListenAddr,
		Handler:           httplog.Middleware(httpMux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() { errCh <- httpSrv.ListenAndServe() }()

	log.Printf("account core listening: grpc=%s http=%s", cfg.GRPCListenAddr, cfg.HTTPListenAddr)

	select {
	case <-ctx.Done():
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	stop()
	healthSrv.Shutdown()
	drain(6*time.Second, grpcSrv, httpSrv)
	return nil
}
