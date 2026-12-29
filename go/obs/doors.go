// The doors (docs/designs/fleet-telemetry.md, "Programs and doors"): the one start of a program and the one way to make an
// HTTP client, start a child program and wait, so new code records itself. TestGoroutineRule in go/errtrack refuses the
// raw forms.
package obs

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Main names the program for its spans; every func main calls it. Where the spans go is the program's next step:
// SetSink, a Spool, BatchFiles or a Buffer.
func Main(service, version string) {
	Service, Version = service, version
	if HostID == "" {
		HostID, _ = os.Hostname()
	}
}

// root is the parent of spans that have none in their context, in a program that is one run (fleet-update).
var root atomic.Pointer[Span]

// Root begins the one span of a run: every later span without a parent is its child. The returned func ends it.
func Root(name string) func(error) {
	_, s := Start(context.Background(), name, KindInternal)
	root.Store(s)
	return func(err error) {
		root.Store(nil)
		s.End(err)
	}
}

// Under makes this process part of the run whose span the traceparent names: every later span without a parent is that
// span's child, and every span without a run of its own is the execution's. An invalid traceparent changes nothing.
func Under(traceparent, executionID string) {
	if trace, span, ok := ParseTraceparent(traceparent); ok {
		root.Store(&Span{TraceID: trace, SpanID: span, ExecutionID: opt(executionID)})
	}
}

type ctxLabels struct{}

// WithLabels returns ctx whose spans carry the attribute, so work below a repository or a pull request says which.
func WithLabels(ctx context.Context, key, value string) context.Context {
	old, _ := ctx.Value(ctxLabels{}).(map[string]string)
	m := map[string]string{key: value}
	for k, v := range old {
		if k != key {
			m[k] = v
		}
	}
	return context.WithValue(ctx, ctxLabels{}, m)
}

// pgUse is what the database did for a span and the spans under it.
type pgUse struct {
	mu             sync.Mutex
	calls          uint32
	total, longest time.Duration
	name           string // of the longest statement
}

// Statement counts one database statement on the span and on the spans above it in this process.
func (s *Span) Statement(name string, d time.Duration) {
	for ; s != nil; s = s.parent {
		u := s.pg
		if u == nil {
			continue
		}
		u.mu.Lock()
		u.calls++
		u.total += d
		if d >= u.longest {
			u.longest, u.name = d, name
		}
		u.mu.Unlock()
	}
}

func (s *Span) finishStatements() {
	u := s.pg
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.calls == 0 {
		return
	}
	calls, ms := u.calls, float32(u.total.Microseconds())/1000
	s.PgCalls, s.PgMs = &calls, &ms
	s.Set("db.slowest_statement", u.name)
	s.Set("db.slowest_statement_us", strconv.FormatInt(u.longest.Microseconds(), 10))
}

type unrecordedKey struct{}

// Unrecorded marks calls that get no span of their own: idle polls and the delivery of spans themselves, which would
// record without end.
func Unrecorded(ctx context.Context) context.Context {
	return context.WithValue(ctx, unrecordedKey{}, true)
}

// Client is the door for HTTP clients: c records one client span per call, named <system>.<method>.
func Client(system string, c *http.Client) *http.Client {
	c.Transport = Transport(system, c.Transport)
	return c
}

// Cmd is a child program; its run is one span exec.<program>. Arguments are never recorded.
type Cmd struct {
	*exec.Cmd
	ctx context.Context
	end func(error)
}

// Command is the door for child programs.
func Command(name string, args ...string) *Cmd {
	return &Cmd{Cmd: exec.Command(name, args...), ctx: context.Background()}
}

// CommandContext is Command that ends the program with ctx.
func CommandContext(ctx context.Context, name string, args ...string) *Cmd {
	return &Cmd{Cmd: exec.CommandContext(ctx, name, args...), ctx: ctx}
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_.@+-]`)

// Child begins the span of a child program that another door runs (supervise); end takes the error of its start or wait.
// An exit status is the program's answer, not a failure: it is recorded as fleet.exit_code.
func Child(ctx context.Context, path string) (end func(error)) {
	program := unsafeName.ReplaceAllString(filepath.Base(path), "_")
	if len(program) > 64 {
		program = program[:64]
	}
	_, s := Start(ctx, "exec."+program, KindInternal)
	s.Set("fleet.program", program)
	return func(err error) {
		var exit *exec.ExitError
		switch {
		case !errors.As(err, &exit):
		case ctx.Err() != nil:
			err = ctx.Err() // CommandContext ended it: a timeout or a cancel, not a failure of the program
		case exit.ExitCode() >= 0:
			s.Set("fleet.exit_code", strconv.Itoa(exit.ExitCode()))
			err = nil
		}
		s.End(err)
	}
}

// RunCmd runs a raw command that came out of a door.
func RunCmd(c *exec.Cmd) error { return (&Cmd{Cmd: c, ctx: context.Background()}).Run() }

func (c *Cmd) Run() error {
	end := Child(c.ctx, c.Path)
	err := c.Cmd.Run()
	end(err)
	return err
}

func (c *Cmd) Output() ([]byte, error) {
	end := Child(c.ctx, c.Path)
	out, err := c.Cmd.Output()
	end(err)
	return out, err
}

func (c *Cmd) CombinedOutput() ([]byte, error) {
	end := Child(c.ctx, c.Path)
	out, err := c.Cmd.CombinedOutput()
	end(err)
	return out, err
}

func (c *Cmd) Start() error {
	c.end = Child(c.ctx, c.Path)
	err := c.Cmd.Start()
	if err != nil {
		c.end(err)
		c.end = nil
	}
	return err
}

func (c *Cmd) Wait() error {
	err := c.Cmd.Wait()
	if c.end != nil {
		c.end(err)
		c.end = nil
	}
	return err
}

// Wait is the door for a wait that the caller chose: span wait.<name> from now until end is called.
func Wait(ctx context.Context, name string) (end func(error)) {
	if From(ctx) == nil {
		return func(error) {} // a wait outside any work names nothing
	}
	_, s := Start(ctx, "wait."+strings.ReplaceAll(name, ":", "."), KindInternal)
	return s.End
}
