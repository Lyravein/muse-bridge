// Command muse-bridge runs the single-account OpenAI-compatible gateway for muse.ai.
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
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"muse-bridge/internal/api"
	"muse-bridge/internal/config"
	"muse-bridge/internal/dnsfix"
	"muse-bridge/internal/media"
	"muse-bridge/internal/muse"
	"muse-bridge/internal/session"
	"muse-bridge/internal/store"
	"muse-bridge/web"
)

type runtimeApp struct {
	Config   *config.Config
	Store    *store.Store
	Media    *media.Manager
	Client   *muse.DirectClient
	Sessions *session.Manager
	Handler  http.Handler
}

func (r *runtimeApp) Close() {
	if r.Client != nil {
		_ = r.Client.Close()
	}
}

func buildRuntime(cfg *config.Config) (*runtimeApp, error) {
	st, err := store.Open(cfg.DataDir, cfg.MaxLogEntries)
	if err != nil {
		return nil, fmt.Errorf("store open: %w", err)
	}
	retention := time.Duration(cfg.MediaRetentionDays) * 24 * time.Hour
	med, err := media.NewManager(filepath.Join(cfg.DataDir, "media"), retention)
	if err != nil {
		return nil, fmt.Errorf("media init: %w", err)
	}
	client, err := muse.NewDirectClient(cfg, st)
	if err != nil {
		return nil, fmt.Errorf("muse client init: %w", err)
	}
	sessions, err := session.NewManager(st, client, cfg.MaxThreadTurns, cfg.SessionIdleTTL)
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("session manager init: %w", err)
	}
	dashFS, err := web.DashboardFS()
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("dashboard assets: %w", err)
	}
	extZip, err := web.ExtensionZipBytes()
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("extension archive: %w", err)
	}
	handler := api.NewHandler(api.ServerDeps{
		Config:       cfg,
		Store:        st,
		Client:       client,
		Sessions:     sessions,
		Media:        med,
		DashboardFS:  dashFS,
		ExtensionZip: extZip,
	})
	return &runtimeApp{
		Config:   cfg,
		Store:    st,
		Media:    med,
		Client:   client,
		Sessions: sessions,
		Handler:  handler,
	}, nil
}

func main() {
	dnsfix.InstallDefaultResolver("")

	dataDir := os.Getenv("MUSE_DATA_DIR")
	if dataDir == "" {
		dataDir = "data"
	}
	cfg, err := config.Load(dataDir)
	if err != nil {
		log.Fatalf("muse-bridge config error: %v", err)
	}

	rt, err := buildRuntime(cfg)
	if err != nil {
		log.Fatalf("muse-bridge startup error: %v", err)
	}
	defer rt.Close()

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	go runMaintenanceLoop(bgCtx, rt)

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	scheme := "http"
	if cfg.TLSCertFile != "" && cfg.TLSKeyFile != "" {
		scheme = "https"
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           rt.Handler,
		ReadHeaderTimeout: 30 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("muse-bridge listening on %s://%s", scheme, addr)
		log.Printf("dashboard: %s://%s/dashboard/", scheme, addr)
		forcePrint := shouldPrintStartupKeys(os.Getenv("MUSE_PRINT_KEYS"))
		apiLine, adminLine := formatStartupKeyLines(cfg, forcePrint)
		log.Print(apiLine)
		log.Print(adminLine)
		if scheme == "https" {
			errCh <- srv.ListenAndServeTLS(cfg.TLSCertFile, cfg.TLSKeyFile)
		} else {
			errCh <- srv.ListenAndServe()
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Printf("received %s, shutting down...", sig)
	case serveErr := <-errCh:
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			log.Fatalf("server error: %v", serveErr)
		}
		return
	}

	bgCancel()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutCancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		log.Printf("graceful shutdown error: %v", err)
	}
}

func shouldPrintStartupKeys(raw string) bool {
	v := strings.TrimSpace(raw)
	return v == "1" || strings.EqualFold(v, "true")
}

func formatStartupKeyLines(cfg *config.Config, forcePrint bool) (string, string) {
	if cfg.KeysGenerated || forcePrint {
		return fmt.Sprintf("API_KEY:   %s", cfg.APIKey), fmt.Sprintf("ADMIN_KEY: %s", cfg.AdminKey)
	}
	return fmt.Sprintf("API_KEY:   %s (full keys in %s/config.json; set MUSE_PRINT_KEYS=1 to print)", config.MaskKey(cfg.APIKey), cfg.DataDir),
		fmt.Sprintf("ADMIN_KEY: %s", config.MaskKey(cfg.AdminKey))
}

func runMaintenanceLoop(ctx context.Context, rt *runtimeApp) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if n, err := rt.Media.PruneExpired(now); err != nil {
				log.Printf("media prune error: %v", err)
			} else if n > 0 {
				log.Printf("pruned %d expired media file(s)", n)
			}
			if n, err := rt.Sessions.SweepIdle(ctx); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("session idle sweep error: %v", err)
			} else if n > 0 {
				log.Printf("swept %d idle side chat(s)", n)
			}
		}
	}
}
