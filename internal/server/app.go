package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"github.com/mathieuHa/resticgui/internal/auth"
	"github.com/mathieuHa/resticgui/internal/hooks"
	"github.com/mathieuHa/resticgui/internal/jobs"
	"github.com/mathieuHa/resticgui/internal/legacy"
	"github.com/mathieuHa/resticgui/internal/metrics"
	"github.com/mathieuHa/resticgui/internal/notify"
	"github.com/mathieuHa/resticgui/internal/restic"
	"github.com/mathieuHa/resticgui/internal/scheduler"
	"github.com/mathieuHa/resticgui/internal/secrets"
	"github.com/mathieuHa/resticgui/internal/store"
)

// Config configures Start.
type Config struct {
	// Database is the SQLite file of the store, created if missing.
	Database string
	// LegacyDatabase is a database of resticgui v0.1. When it exists and
	// Database does not, it is imported on the first start.
	LegacyDatabase string
	// KeyFile holds the secrets key, created if missing; $RESTICGUI_SECRET_KEY wins.
	KeyFile string
	// ResticBin is the restic binary, "restic" looks it up in PATH.
	ResticBin string
	// Workers is how many jobs may run at once.
	Workers int
	// Schedule runs the schedules; off is for tests and one-off runs.
	Schedule bool
	// Roots bound the paths the API accepts; empty allows any.
	Roots []string
	// Username and PasswordHash (bcrypt) protect the API. Without a hash, a
	// first password is generated into InitialPasswordFile(KeyFile), unless
	// AuthDisabled leaves the API open.
	Username     string
	PasswordHash string
	AuthDisabled bool
	// Version is reported by GET /version.
	Version string
	// HookCommands allows command hooks, which run with ResticGUI's rights.
	HookCommands bool
	// Metrics serves Prometheus metrics at /metrics, behind MetricsToken
	// (a bearer token) when it is set.
	Metrics      bool
	MetricsToken string
	// Listen is the address the server listens on, to warn when it is open
	// to the network without a login.
	Listen string
	// AllowedHosts are the host names the server is reached by, besides IP
	// addresses and localhost, checked when there is no login.
	AllowedHosts []string
}

// App is the running API: store, job manager and scheduler.
type App struct {
	Store   *store.Store
	Jobs    *jobs.Manager
	stopped chan struct{}
	stop    context.CancelFunc
}

// Start opens the store (importing a legacy database the first time),
// recovers interrupted jobs, starts the scheduler and mounts the API on
// router under BasePath.
func Start(ctx context.Context, cfg Config, router gin.IRouter) (*App, error) {
	roots, err := NewRoots(cfg.Roots)
	if err != nil {
		return nil, err
	}
	key, err := secrets.LoadKey(cfg.KeyFile)
	if err != nil {
		return nil, err
	}
	box, err := secrets.New(key)
	if err != nil {
		return nil, err
	}
	st, err := openStore(ctx, cfg, box)
	if err != nil {
		return nil, err
	}
	guard, err := newAuth(cfg, key, storeSessions{st})
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	if !guard.Enabled() {
		if loopback(cfg.Listen) {
			log.Warn().Msg("no auth.password_hash configured: anyone who can reach this machine's 127.0.0.1 can use the API")
		} else {
			log.Warn().Str("listen", cfg.Listen).Msg("no auth.password_hash configured and listening on every address: anyone who can reach this port controls the backups and the files of this machine; set a password (resticgui hash-password) unless only this machine can reach it")
		}
	}

	runner := restic.NewRunner(cfg.ResticBin)
	runner.AllowCommands = cfg.HookCommands
	if version, err := runner.CheckVersion(ctx); err != nil {
		// keep serving: settings can still be edited, and jobs report the error
		log.Error().Err(err).Msg("restic is not usable")
	} else {
		log.Info().Str("version", version).Msg("restic found")
	}

	broker := jobs.NewBroker()
	manager := jobs.New(st, box, runner, broker, jobs.Options{Workers: cfg.Workers, Hooks: hooks.Runner{Commands: cfg.HookCommands}})
	if n, err := manager.Recover(ctx); err != nil {
		_ = st.Close()
		return nil, err
	} else if n > 0 {
		log.Warn().Int64("jobs", n).Msg("marked jobs left unfinished by the previous run as interrupted")
	}
	sched := scheduler.New(st, manager, nil)
	alerts := &notify.Service{Store: st, Box: box, Events: broker, Busy: manager.Busy}

	runCtx, stop := context.WithCancel(context.Background())
	app := &App{Store: st, Jobs: manager, stopped: make(chan struct{}), stop: stop}
	notified := make(chan struct{})
	go func() {
		defer close(notified)
		alerts.Run(runCtx)
	}()
	go func() {
		defer close(app.stopped)
		defer func() { <-notified }()
		if cfg.Schedule {
			_ = sched.Run(runCtx)
		}
	}()

	if cfg.Metrics {
		if cfg.MetricsToken == "" && guard.Enabled() {
			log.Warn().Msg("metrics.token is not set: /metrics is open to anyone who can reach it")
		}
		router.GET("/metrics", gin.WrapH(metrics.Handler(st, cfg.MetricsToken)))
	}
	(&Server{
		Store: st, Box: box, Restic: runner, Jobs: manager, Scheduler: sched, Roots: roots, Auth: guard, Version: cfg.Version,
		Notify: alerts, HookCommands: cfg.HookCommands, Metrics: cfg.Metrics,
	}).Register(router.Group(BasePath, Guard(cfg.AllowedHosts, !guard.Enabled())))
	return app, nil
}

// InitialPasswordFile is where the first password is generated, next to
// the secrets key: only who can read the key can read it.
func InitialPasswordFile(keyFile string) string {
	return filepath.Join(filepath.Dir(keyFile), "initial-password")
}

// newAuth protects the API with the configured password, else with a
// generated one, unless the login is turned off.
func newAuth(cfg Config, key []byte, sessions auth.Sessions) (*auth.Auth, error) {
	file := InitialPasswordFile(cfg.KeyFile)
	switch {
	case cfg.PasswordHash != "":
		if _, err := os.Stat(file); err == nil {
			log.Info().Str("file", file).Msg("auth.password_hash is set, so the generated first password no longer works: delete its file")
		}
		return auth.New(cfg.Username, cfg.PasswordHash, key, sessions)
	case cfg.AuthDisabled:
		return auth.New(cfg.Username, "", key, sessions)
	}
	username := cfg.Username
	if username == "" {
		username = "admin"
	}
	password, created, err := initialPassword(file)
	if err != nil {
		return nil, fmt.Errorf("first password (set auth.password_hash, or auth.disabled: true): %w", err)
	}
	msg := "no auth.password_hash configured: log in with the generated password in this file, then set your own with resticgui hash-password"
	if created {
		msg = "no auth.password_hash configured: generated a first password into this file; log in with it, then set your own with resticgui hash-password"
	}
	log.Warn().Str("username", username).Str("file", file).Msg(msg)
	a, err := auth.NewWithPassword(username, password, key, sessions)
	if err != nil {
		return nil, err
	}
	a.InitialPasswordFile = file
	return a, nil
}

// initialPassword reads the first password from file, or generates it there
// readable by the owner only.
func initialPassword(file string) (password string, created bool, err error) {
	info, err := os.Stat(file)
	if err == nil {
		if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
			return "", false, fmt.Errorf("%s is accessible by other users, run: chmod 600 %s", file, file)
		}
		b, err := os.ReadFile(file) // #nosec G304 -- next to the key file named in the configuration
		if err != nil {
			return "", false, err
		}
		password = strings.TrimSpace(string(b))
		if len(password) < 8 {
			return "", false, fmt.Errorf("%s holds no password of 8 characters or more", file)
		}
		return password, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		return "", false, err
	}
	password = base64.RawURLEncoding.EncodeToString(b)
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- next to the key file named in the configuration
	if err != nil {
		return "", false, err
	}
	if _, err := f.WriteString(password + "\n"); err != nil {
		_ = f.Close()
		return "", false, err
	}
	return password, true, f.Close()
}

// loopback reports whether addr (host:port) listens on this machine only.
func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func openStore(ctx context.Context, cfg Config, box *secrets.Box) (*store.Store, error) {
	_, err := os.Stat(cfg.Database)
	fresh := errors.Is(err, os.ErrNotExist)
	importLegacy := false
	if fresh && cfg.LegacyDatabase != "" {
		if _, err := os.Stat(cfg.LegacyDatabase); err == nil {
			importLegacy = true
		}
	}

	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", cfg.Database, err)
	}
	if !importLegacy {
		return st, nil
	}

	report, err := legacy.Import(ctx, cfg.LegacyDatabase, st, box)
	if err != nil {
		_ = st.Close()
		for _, f := range []string{cfg.Database, cfg.Database + "-wal", cfg.Database + "-shm"} {
			_ = os.Remove(f)
		}
		return nil, fmt.Errorf("import %s: %w", cfg.LegacyDatabase, err)
	}
	log.Info().Str("from", cfg.LegacyDatabase).Strs("imported", report.Imported).Msg("imported the v0.1 database")
	for _, s := range report.Skipped {
		log.Warn().Str("repository", s).Msg("legacy import: skipped")
	}
	for _, w := range report.Warnings {
		log.Warn().Msg("legacy import: " + w)
	}
	return st, nil
}

// Close stops the scheduler, interrupts running jobs and closes the store.
func (a *App) Close() error {
	a.stop()
	<-a.stopped
	a.Jobs.Close()
	return a.Store.Close()
}

// Recovery answers 500 to a panicking handler, but lets http.ErrAbortHandler
// through so that the server cuts the connection, which is how a download
// that fails midway tells the client it is incomplete.
func Recovery() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler { //nolint:errorlint // sentinel value, compared as http does
					panic(v)
				}
				log.Error().Interface("panic", v).Str("path", c.Request.URL.Path).Msg("handler panicked")
				if !c.Writer.Written() {
					c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
				}
			}
		}()
		c.Next()
	}
}

// Logger logs one line per request, without the query string, which can
// carry file paths.
func Logger() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()
		if strings.HasPrefix(c.Request.URL.Path, BasePath) {
			log.Debug().Str("method", c.Request.Method).Str("path", c.Request.URL.Path).Int("status", c.Writer.Status()).Msg("request")
		}
	}
}
