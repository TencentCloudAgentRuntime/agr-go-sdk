// Package runtime owns one Sandbox data-plane generation and every handle
// created from it. It does not depend on the public ags facade.
package runtime

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/dataplane"
	"github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/model"
)

type invalidator interface{ invalidate() error }

// DirectConfig configures one generation backed by an already-provisioned
// runtime endpoint and access token or token provider.
type DirectConfig struct {
	BaseURL        string
	AccessToken    string
	TokenProvider  func(context.Context) (string, error)
	HTTPClient     *http.Client
	RequestTimeout time.Duration
}

// Generation owns immutable connection material, cancellation, and children.
type Generation struct {
	wire        *dataplane.Client
	timeout     time.Duration
	closeCode   string
	closeReason string
	mu          sync.Mutex
	handles     []invalidator
	closed      bool
	lifetime    context.Context
	cancel      context.CancelCauseFunc
}

// NewGeneration creates one private generation.
func NewGeneration(wire *dataplane.Client, timeout time.Duration) *Generation {
	lifetime, cancel := context.WithCancelCause(context.Background())
	return &Generation{
		wire:        wire,
		timeout:     timeout,
		closeCode:   model.InstancePaused,
		closeReason: "INSTANCE_PAUSED",
		lifetime:    lifetime,
		cancel:      cancel,
	}
}

// NewDirectGeneration creates one private generation for direct runtime access
// without Cloud control-plane orchestration.
func NewDirectGeneration(cfg DirectConfig) *Generation {
	wire := dataplane.NewDirect(cfg.BaseURL, cfg.AccessToken, cfg.TokenProvider, cfg.HTTPClient)
	lifetime, cancel := context.WithCancelCause(context.Background())
	return &Generation{
		wire:        wire,
		timeout:     cfg.RequestTimeout,
		closeCode:   model.Conflict,
		closeReason: "CONNECTION_CLOSED",
		lifetime:    lifetime,
		cancel:      cancel,
	}
}

func (g *Generation) closedError(operation string) error {
	return failure(g.closeCode, operation, g.closeReason)
}

type valueContext struct {
	context.Context
	values context.Context
}

func (c valueContext) Deadline() (time.Time, bool) {
	if c.values != nil {
		return c.values.Deadline()
	}
	return c.Context.Deadline()
}

func (c valueContext) Value(key any) any {
	if v := c.Context.Value(key); v != nil {
		return v
	}
	if c.values != nil {
		return c.values.Value(key)
	}
	return nil
}

func (g *Generation) lifetimeChild(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Make the generation the direct parent so Close synchronously invalidates
	// every delivered handle before returning. The caller context is the
	// secondary cancellation source and never outlives the generation.
	child, cancel := context.WithCancelCause(g.lifetime)
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	if cause := context.Cause(ctx); cause != nil {
		cancel(cause)
	}
	return child, func() { stop(); cancel(context.Canceled) }
}

func (g *Generation) operation(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	child, finish := g.lifetimeChild(ctx)
	return valueContext{Context: child, values: ctx}, finish
}

func (g *Generation) requestOperation(ctx context.Context) (context.Context, func(), func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Keep the cancellation chain value-free inside valueContext so long-lived
	// streams can derive control contexts without inheriting Start/Connect values.
	child, finishLifetime := g.lifetimeChild(ctx)
	request, cancel := context.WithCancelCause(child)
	var timer *time.Timer
	if g.timeout > 0 {
		timer = time.AfterFunc(g.timeout, func() { cancel(context.DeadlineExceeded) })
	}
	stopBudget := func() {
		if timer != nil {
			timer.Stop()
		}
	}
	var once sync.Once
	finish := func() {
		once.Do(func() { stopBudget(); cancel(context.Canceled); finishLifetime() })
	}
	return valueContext{Context: request, values: ctx}, finish, stopBudget
}

func (g *Generation) register(handle invalidator) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return g.closedError("dataPlane")
	}
	g.handles = append(g.handles, handle)
	return nil
}

func (g *Generation) unregister(handle invalidator) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, current := range g.handles {
		if current == handle {
			g.handles = append(g.handles[:i], g.handles[i+1:]...)
			return
		}
	}
}

// Close invalidates local children without sending remote mutation signals.
func (g *Generation) Close() error {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed = true
	g.cancel(g.closedError("dataPlane"))
	handles := append([]invalidator(nil), g.handles...)
	g.handles = nil
	g.mu.Unlock()
	for _, handle := range handles {
		_ = handle.invalidate()
	}
	return nil
}

// Ready probes the current runtime without retaining a handle.
func (g *Generation) Ready(ctx context.Context) error {
	if _, err := g.List(ctx, "/tmp", 1, "user"); err == nil {
		return nil
	}
	_, err := g.List(ctx, "/tmp", 1, "root")
	return err
}
