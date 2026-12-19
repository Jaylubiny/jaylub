package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"jaylub/internal/auth"
	"jaylub/internal/bot"
	"jaylub/internal/dashboard"
	"jaylub/internal/email"
	"jaylub/internal/music"
	router "jaylub/internal/routers"
	"jaylub/internal/views"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	authService, err := auth.New("internal/database/users.db")
	if err != nil {
		return err
	}
	defer authService.Close()

	musicStore, err := music.OpenStore("internal/database/music.db")
	if err != nil {
		return err
	}
	defer musicStore.Close()

	// Initialize Email Service
	resendKey := os.Getenv("RESEND_API_KEY")
	domain := os.Getenv("MY_DOMAIN")
	secret := os.Getenv("WEBHOOK_SECRET")

	emailService, err := email.New("internal/database/emails.db", resendKey, domain, secret)
	if err != nil {
		return fmt.Errorf("failed to initialize email service: %w", err)
	}
	defer emailService.Close()
	retentionCleanupDone := make(chan struct{})
	go func() {
		defer close(retentionCleanupDone)
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				deleted, err := emailService.PurgeExpiredEmails()
				if err != nil {
					log.Printf("email retention cleanup failed: %v", err)
					continue
				}
				if deleted > 0 {
					log.Printf("email retention cleanup permanently deleted %d expired messages", deleted)
				}
			}
		}
	}()
	defer func() {
		stop()
		<-retentionCleanupDone
	}()

	profileRenderer := views.NewRenderer("web/templates")
	profileRenderer.SetDB(authService.DB())

	token := os.Getenv("DISCORD_BOT_TOKEN")
	if token == "" {
		return errors.New("DISCORD_BOT_TOKEN environment variable is missing")
	}

	basicRouter, err := router.Basic(authService)
	if err != nil {
		return fmt.Errorf("initialize main router: %w", err)
	}

	discordBot, err := bot.NewBot(token)
	if err != nil {
		return fmt.Errorf("failed to initialize Discord bot: %w", err)
	}
	defer discordBot.Stop()

	servers := []*http.Server{
		newHTTPServer(":8080", basicRouter),
		newHTTPServer(":8090", router.Company(authService)),
		newEmailHTTPServer(router.Email(emailService, authService)), // Dedicated Email Server
		newMusicHTTPServer(music.SiteAuthMiddleware(
			authService.Middleware,
			music.NewHandler(musicStore, "./data/mp3s", func(user music.User) views.PageData {
				return profileRenderer.ProfileMenuData(auth.User{
					ID:       user.ID,
					Username: user.Username,
				})
			}),
			func(r *http.Request) (int64, string, bool) {
				user, ok := auth.UserFromContext(r.Context())
				return user.ID, user.Username, ok
			},
		)),
	}

	errCh := make(chan error, len(servers)+1)

	for _, srv := range servers {
		go func(srv *http.Server) {
			if err := startServer(srv); err != nil {
				errCh <- err
			}
		}(srv)
	}

	dashboardServer, closeDashboard := startDashboard(authService, musicStore, emailService)
	defer closeDashboard()

	go func() {
		// A Discord outage or a bad bot token must not take the website down,
		// so a bot failure is logged instead of stopping every HTTP server.
		if err := discordBot.Start(ctx); err != nil && ctx.Err() == nil {
			log.Printf("Discord bot failed to start; the website keeps running: %v", err)
		}
	}()

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-errCh:
		runErr = fmt.Errorf("application component failed: %w", err)
		stop()
	}

	fmt.Println("Shutting down gracefully...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(shutdownCtx); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("HTTP server %s shutdown failed: %w", srv.Addr, err))
		}
	}
	if dashboardServer != nil {
		if err := dashboardServer.Shutdown(shutdownCtx); err != nil {
			log.Printf("dashboard shutdown failed: %v", err)
		}
	}
	return runErr
}

// defaultDashboardAddr is the local admin dashboard's port. It is not in the
// cloudflared ingress and refuses anything but local-network clients.
const defaultDashboardAddr = ":9020"

// startDashboard starts the local-network admin dashboard. Set DASHBOARD_ADDR
// to change its address or to "off" to disable it. A dashboard problem is
// logged and never stops the website.
func startDashboard(authService *auth.Service, musicStore *music.Store, emailService *email.Service) (*http.Server, func()) {
	addr := strings.TrimSpace(os.Getenv("DASHBOARD_ADDR"))
	if addr == "" {
		addr = defaultDashboardAddr
	}
	if strings.EqualFold(addr, "off") {
		return nil, func() {}
	}
	store, err := dashboard.OpenStore("internal/database/dashboard.db")
	if err != nil {
		log.Printf("Dashboard disabled: %v", err)
		return nil, func() {}
	}
	dash, err := dashboard.New(dashboard.Config{
		UsersDB:        authService.DB(),
		MusicDB:        musicStore.DB(),
		MusicUploadDir: "./data/mp3s",
		EmailDBPath:    "internal/database/emails.db",
		Mail:           emailService,
		DataDir:        "internal/database",
		ExtraHosts:     strings.Split(os.Getenv("DASHBOARD_HOSTS"), ","),
	}, store)
	if err != nil {
		store.Close()
		log.Printf("Dashboard disabled: %v", err)
		return nil, func() {}
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           dash.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		fmt.Println("Local dashboard running on " + addr + " (local network only)")
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("Dashboard stopped; the website keeps running: %v", err)
		}
	}()
	return srv, func() { store.Close() }
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// newEmailHTTPServer allows time for 25 MB attachment uploads from slow
// connections and for relaying them to the email provider.
func newEmailHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              ":9010",
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      6 * time.Minute,
		IdleTimeout:       120 * time.Second,
	}
}

func newMusicHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              ":9000",
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      0,
		IdleTimeout:       2 * time.Minute,
	}
}

func startServer(srv *http.Server) error {
	fmt.Println("Server running on " + srv.Addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("HTTP server %s failed: %w", srv.Addr, err)
	}
	return nil
}
