// Package config reads settings from the environment.
package config

import "os"

type Config struct {
	DatabaseURL    string // MIVPORT_DATABASE_URL
	ListenAddr     string // MIVPORT_LISTEN_ADDR, default ":8080"
	MigrateOnStart bool   // MIVPORT_MIGRATE_ON_START, default true
	MediaDir       string // MIVPORT_MEDIA_DIR, where photos are stored, default "./data/media"
	MediaURL       string // MIVPORT_MEDIA_URL, public base URL of MediaDir, default "/media"
	ExportDir      string // MIVPORT_EXPORT_DIR, built by importer/export.sh, served at /exports/
	TrustProxy     bool   // MIVPORT_TRUST_PROXY: take the client address from X-Forwarded-For
}

func FromEnv() Config {
	return Config{
		DatabaseURL:    env("MIVPORT_DATABASE_URL", "postgres://mivport:mivport@localhost:5433/mivport"),
		ListenAddr:     env("MIVPORT_LISTEN_ADDR", ":8080"),
		MigrateOnStart: env("MIVPORT_MIGRATE_ON_START", "true") == "true",
		MediaDir:       env("MIVPORT_MEDIA_DIR", "./data/media"),
		MediaURL:       env("MIVPORT_MEDIA_URL", "/media"),
		ExportDir:      env("MIVPORT_EXPORT_DIR", "./data/exports"),
		TrustProxy:     env("MIVPORT_TRUST_PROXY", "false") == "true",
	}
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}
