// Command mivport runs the mivport API.
//
//	mivport serve     migrate (unless MIVPORT_MIGRATE_ON_START=false) and serve HTTP
//	mivport migrate   apply pending migrations and exit
//	mivport set-role <username> <contributor|trusted|moderator|admin>
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"mivport/internal/api"
	"mivport/internal/config"
	"mivport/internal/db"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch cmd {
	case "serve":
		err = serve(ctx, log)
	case "migrate":
		err = migrate(ctx, log)
	case "set-role":
		err = setRole(ctx, os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q (want serve, migrate or set-role)", cmd)
	}
	if err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func migrate(ctx context.Context, log *slog.Logger) error {
	cfg := config.FromEnv()
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	applied, err := db.Migrate(ctx, pool)
	log.Info("migrations", "applied", applied)
	return err
}

func setRole(ctx context.Context, args []string) error {
	if len(args) != 2 {
		return errors.New("usage: mivport set-role <username> <contributor|trusted|moderator|admin>")
	}
	pool, err := db.Open(ctx, config.FromEnv().DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	// Logged with no acting user: done on the server.
	var n int
	err = pool.QueryRow(ctx, `WITH old AS (
		  SELECT id, role FROM core.app_user WHERE username = $1 FOR UPDATE),
		upd AS (
		  UPDATE core.app_user u SET role = $2 FROM old WHERE u.id = old.id RETURNING u.id),
		log AS (
		  INSERT INTO core.user_log (user_id, action, old_role, new_role)
		  SELECT id, 'role', role, $2 FROM old WHERE role <> $2)
		SELECT count(*) FROM upd`, args[0], args[1]).Scan(&n)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("no user %q", args[0])
	}
	fmt.Printf("%s is now %s\n", args[0], args[1])
	return nil
}

func serve(ctx context.Context, log *slog.Logger) error {
	cfg := config.FromEnv()
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if cfg.MigrateOnStart {
		applied, err := db.Migrate(ctx, pool)
		if err != nil {
			return err
		}
		log.Info("migrations", "applied", applied)
	}

	a := api.New(pool, log, api.Options{MediaDir: cfg.MediaDir, MediaURL: cfg.MediaURL, ExportDir: cfg.ExportDir, TrustProxy: cfg.TrustProxy})
	go a.PurgePhotoFiles(ctx) // files of photos deleted while a purge failed
	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           a.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.ListenAddr)
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
