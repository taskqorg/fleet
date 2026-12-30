package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"runtime/debug"
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// GET /api/health: public, no secrets. The commit comes from the Go build's VCS stamp, the build time from the
// binary's file time (ponytail: an -ldflags stamp if the file time ever stops meaning build time).
var healthApp *App

// healthReply: GET /api/health's body, fields in the byte order the map reply wrote them; a value not known is null.
type healthReply struct {
	AutoUpdate string        `json:"autoUpdate"`
	Built      *string       `json:"built"`
	Commit     *string       `json:"commit"`
	CommitTime *string       `json:"commitTime"`
	Database   string        `json:"database"`
	Dirty      *bool         `json:"dirty"`
	Version    string        `json:"version"`
	Writes     *healthWrites `json:"writes"`
}

type healthWrites struct {
	Waiters      int   `json:"waiters"`
	OldestWaitMs int64 `json:"oldestWaitMs"`
	PoolInUse    int32 `json:"poolInUse"`
}

func init() {
	onStart(func(_ context.Context, a *App) { healthApp = a })
	publicRoute("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		out := healthReply{Version: version, AutoUpdate: "on", Database: "unknown"}
		if bi, ok := debug.ReadBuildInfo(); ok {
			for _, s := range bi.Settings {
				switch s.Key {
				case "vcs.revision":
					out.Commit = &s.Value
				case "vcs.time":
					out.CommitTime = &s.Value
				case "vcs.modified":
					dirty := s.Value == "true"
					out.Dirty = &dirty
				}
			}
		}
		if exe, err := os.Executable(); err == nil {
			if st, err := os.Stat(exe); err == nil {
				built := st.ModTime().UTC().Format(time.RFC3339)
				out.Built = &built
			}
		}
		code := 503 // still starting until startAll ran
		if a := healthApp; a != nil {
			waiters, oldest := a.store.globalQueue.waiting()
			dbWaiters, dbOldest := a.store.globalDBWait.waiting()
			out.Writes = &healthWrites{
				Waiters: waiters + dbWaiters, OldestWaitMs: max(oldest, dbOldest).Milliseconds(), PoolInUse: a.store.pool.Stat().AcquiredConns(),
			}
			code = 200
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			if autoUpdate, err := a.store.probeDatabase(ctx); err == nil {
				out.Database, out.AutoUpdate = "ok", autoUpdate
			} else {
				out.Database, code = "unreachable", 503
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(out)
	})
}

func (s *Store) probeDatabase(ctx context.Context) (string, error) {
	// Neither pool's checkout pressure should determine PostgreSQL reachability.
	cfg := s.pool.Config().ConnConfig
	cfg.Tracer = nil
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return "", err
	}
	defer conn.Close(ctx)
	if err := conn.Ping(ctx); err != nil {
		return "", err
	}
	if host := pds18Host(); host != "" {
		if setting, err := db.New(conn).HostAutoUpdate(ctx, "host:"+host); err == nil {
			return setting, nil
		}
	}
	return "on", nil
}
