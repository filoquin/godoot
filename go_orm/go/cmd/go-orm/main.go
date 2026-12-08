// go-orm is the standalone service: it loads the schema exported by the go_orm
// addon, reloads it when Odoo signals a registry change, and serves search_read
// over HTTP.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"godoot/orm"
)

func main() {
	dsn := flag.String("dsn", env("GO_ORM_DSN", "postgres://odoo:odoo@db17:5432/godoot"), "Postgres DSN of the Odoo database")
	schemaFile := flag.String("schema", env("GO_ORM_SCHEMA", ""), "schema JSON file (default: read go_orm_schema table)")
	addr := flag.String("addr", env("GO_ORM_ADDR", ":8090"), "HTTP listen address")
	poll := flag.Duration("poll", 5*time.Second, "registry signaling poll interval")
	flag.Parse()
	token := os.Getenv("GO_ORM_TOKEN")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := pgxpool.New(ctx, *dsn)
	if err != nil {
		slog.Error("connect", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	load := func() (*orm.Schema, error) {
		if *schemaFile != "" {
			return orm.LoadSchemaFile(*schemaFile)
		}
		return orm.LoadSchemaDB(ctx, pool)
	}
	schema, err := load()
	if err != nil {
		slog.Error("load schema", "err", err)
		os.Exit(1)
	}
	slog.Info("schema loaded", "generation", schema.ID, "models", schema.ModelCount)
	env := orm.NewEnv(pool, schema)
	if url := os.Getenv("GO_ORM_ODOO_URL"); url != "" {
		// what Go cannot translate is resolved by the go_orm addon
		env = env.WithResolver(&orm.HTTPResolver{URL: url, Token: os.Getenv("GO_ORM_ODOO_TOKEN")})
		slog.Info("resolver enabled", "url", url)
	}

	go watchRegistry(ctx, pool, env, load, *poll)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "generation": env.Schema().ID, "models": env.Schema().ModelCount, "loaded": env.Schema().Loaded()})
	})
	mux.HandleFunc("POST /search_read", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model   string      `json:"model"`
			Domain  orm.Domain  `json:"domain"`
			Fields  []string    `json:"fields"`
			Limit   int         `json:"limit"`
			Offset  int         `json:"offset"`
			Order   string      `json:"order"`
			Context orm.Context `json:"context"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		start := time.Now()
		recs, err := env.WithContext(req.Context).Model(req.Model).SearchRead(r.Context(), req.Domain, req.Fields,
			orm.SearchOptions{Limit: req.Limit, Offset: req.Offset, Order: req.Order})
		if errors.Is(err, orm.ErrAccessDenied) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": err.Error()})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error()})
			return
		}
		w.Header().Set("X-Elapsed", time.Since(start).String())
		writeJSON(w, http.StatusOK, recs)
	})

	srv := &http.Server{Addr: *addr, Handler: auth(token, mux)}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	slog.Info("listening", "addr", *addr, "auth", token != "")
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("http", "err", err)
		os.Exit(1)
	}
}

// watchRegistry switches to a new schema generation when the addon exports one
// (after a module install/upgrade/uninstall). Models load again lazily.
func watchRegistry(ctx context.Context, pool *pgxpool.Pool, env *orm.Env, load func() (*orm.Schema, error), every time.Duration) {
	last := env.Schema().ID
	lastAccess := accessSignal(ctx, pool)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if sig := accessSignal(ctx, pool); sig != lastAccess {
			// ir.access or groups changed: drop the cached rules
			lastAccess = sig
			env.ResetAccessCache()
			slog.Info("access rules reset")
		}
		id, err := orm.LatestSchemaID(ctx, pool)
		if err != nil || id == last || id == 0 {
			continue
		}
		s, err := load()
		if err != nil {
			slog.Warn("reload schema", "err", err)
			continue
		}
		last = s.ID
		env.SetSchema(s)
		slog.Info("schema reloaded", "generation", s.ID, "registry_sequence", s.RegistrySequence, "models", s.ModelCount)
	}
}

// accessSignal changes when Odoo invalidates the caches that hold access rules.
func accessSignal(ctx context.Context, pool *pgxpool.Pool) string {
	var stable, groups *int64
	pool.QueryRow(ctx, `SELECT (SELECT max(id) FROM orm_signaling_stable), (SELECT max(id) FROM orm_signaling_groups)`).Scan(&stable, &groups)
	return fmt.Sprint(deref(stable), "/", deref(groups))
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func auth(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("Authorization")
		if subtle.ConstantTimeCompare([]byte(got), []byte("Bearer "+token)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
