// Package errtrack sends a Fleet service's unexpected errors and panics to Bugsink, Fleet's error tracker
// (docs/designs/fleet-error-tracking.md), with the Sentry protocol through sentry-go. Without a DSN every call is a
// no-op, so tests and development need nothing. Events carry the service, the host and the Fleet version as release;
// no personal data is sent (SendDefaultPII stays off).
package errtrack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"fleet/obs"

	"github.com/getsentry/sentry-go"
)

var enabled atomic.Bool

// Init starts the client for dsn; an empty dsn leaves errtrack off. service is the component (coordinator, executor),
// host the Fleet host id, release the Fleet version.
func Init(dsn, service, host, release string) error {
	if dsn == "" {
		return nil
	}
	err := sentry.Init(sentry.ClientOptions{
		Dsn: dsn, Release: release, Environment: "production", ServerName: host,
		AttachStacktrace: true, SendDefaultPII: false, SampleRate: 1,
	})
	if err != nil {
		return fmt.Errorf("errtrack: %w", err)
	}
	sentry.ConfigureScope(func(s *sentry.Scope) { s.SetTag("service", service) })
	enabled.Store(true)
	return nil
}

// Start is Init plus the obs hook: a panic in an HTTP handler or a pass, and a failed pass, become events tagged with
// the span name. A failed Init is returned and leaves errtrack off.
func Start(dsn, service, host, release string) error {
	if err := Init(dsn, service, host, release); err != nil || !Enabled() {
		return err
	}
	obs.SetFailHook(func(name string, p any, err error) {
		if p != nil {
			// A handler's panic is recovered by net/http and the request goes on; a pass's panic ends the process, so
			// only that one waits for delivery.
			capture(map[string]string{"span": name}, func(h *sentry.Hub) { h.RecoverWithContext(context.Background(), p) })
			if strings.HasPrefix(name, "pass.") {
				Flush(2 * time.Second)
			}
		} else if err != nil && !errors.Is(err, context.Canceled) && Enabled() {
			// One issue per pass: a pass's messages vary (hosts, ids, addresses), and each would open its own issue.
			capture(map[string]string{"span": name}, func(h *sentry.Hub) {
				h.ConfigureScope(func(s *sentry.Scope) { s.SetFingerprint([]string{"pass", name}) })
				h.CaptureException(err)
			})
		}
	})
	return nil
}

// Enabled reports whether events are sent.
func Enabled() bool { return enabled.Load() }

// Capture sends err with tags (the route, the pass); context.Canceled is the caller leaving, not an error.
func Capture(err error, tags map[string]string) {
	if !enabled.Load() || err == nil || errors.Is(err, context.Canceled) {
		return
	}
	capture(tags, func(h *sentry.Hub) { h.CaptureException(err) })
}

// CaptureDiagnostic sends a diagnostic with a caller-owned event ID so the caller can link to it.
func CaptureDiagnostic(id, message string, tags map[string]string) {
	if !enabled.Load() {
		return
	}
	event := sentry.NewEvent()
	event.EventID = sentry.EventID(id)
	event.Message = message
	event.Level = sentry.LevelError
	event.Fingerprint = []string{message}
	capture(tags, func(h *sentry.Hub) { h.CaptureEvent(event) })
}

// capture sends on a clone of the process hub, so concurrent captures never see each other's tags.
func capture(tags map[string]string, send func(*sentry.Hub)) {
	h := sentry.CurrentHub().Clone()
	h.ConfigureScope(func(s *sentry.Scope) {
		for k, v := range tags {
			s.SetTag(k, v)
		}
	})
	send(h)
}

// Panic sends a recovered panic value with tags and waits briefly for delivery, since the process may end with it.
// Call it from the deferred recover; the caller re-panics as before.
func Panic(p any, tags map[string]string) {
	if !enabled.Load() || p == nil {
		return
	}
	capture(tags, func(h *sentry.Hub) { h.RecoverWithContext(context.Background(), p) })
	sentry.Flush(2 * time.Second)
}

// Flush waits up to d for queued events (before exit).
func Flush(d time.Duration) {
	if enabled.Load() {
		sentry.Flush(d)
	}
}

// Go is the one way a Fleet service starts a goroutine: fn runs in it, and a panic is sent (tagged span=name) before it
// is raised again, so it still ends the process as an unrecovered panic does (the service manager restarts it).
func Go(name string, fn func()) {
	go func() {
		defer func() {
			if p := recover(); p != nil {
				Panic(p, map[string]string{"span": name})
				panic(p)
			}
		}()
		fn()
	}()
}

// DSN: FLEET_BUGSINK_DSN when set (set but empty turns error tracking off), else bugsinkDsn of
// config/executor-defaults.json next to the running binary (the release defaults of an executor host), else none.
func DSN() string {
	if v, ok := os.LookupEnv("FLEET_BUGSINK_DSN"); ok {
		return v
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	var d struct {
		BugsinkDSN string `json:"bugsinkDsn"`
	}
	if b, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "config", "executor-defaults.json")); err == nil {
		json.Unmarshal(b, &d)
	}
	return d.BugsinkDSN
}
