package maniflex

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// loggerSetter is an optional interface that DB adapters may implement to
// receive the framework logger. sqlcore.Adapter implements this; the Server
// calls it automatically before AutoMigrate so migration logs go to the
// same sink as the rest of the framework output.
type loggerSetter interface {
	SetLogger(*slog.Logger)
}

// ErrAlreadyStarted is returned when Start, StartWithContext, or StartServices
// is called while the same Server already has an active startup owner.
var ErrAlreadyStarted = errors.New("maniflex: server already started")

// ErrStopped is returned when a startup method is called after the Server has
// stopped, failed to start, or had Shutdown called. A Server is not restartable;
// construct a new one.
var ErrStopped = errors.New("maniflex: server has stopped")

// ErrRegistrationClosed is returned when a route or specification contributor
// is registered after Start or Handler has sealed the server.
var ErrRegistrationClosed = errors.New("maniflex: registration is closed")

type serverState uint8

const (
	serverNew serverState = iota
	serverStarting
	serverRunning
	serverServicesStarting
	serverServicesRunning
	serverStopping
	serverStopped
	serverFailed
)

// Server is the top-level server.
//
// Typical usage — signals handled automatically:
//
//	server := maniflex.New(maniflex.Config{DB: myAdapter})
//	server.MustRegister(User{}, Post{}, Comment{})
//	server.Pipeline.Auth.Register(jwtMiddleware)
//	if err := server.Start(); err != nil {
//	    log.Fatal(err)
//	}
//
// Advanced usage — caller controls the shutdown context:
//
//	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
//	defer stop()
//	if err := server.StartWithContext(ctx); err != nil {
//	    log.Fatal(err)
//	}
//
// # Production readiness
//
// [Server.ValidateProduction] audits the fully configured server for
// production-dangerous defaults — strict validation, bounded database and query
// work, migration disabled, and an explicit protected-or-public decision on
// every mounted route. It is opt-in so development stays convenient, so nothing
// runs it for you; call it after registering everything and before Handler or
// Start. Booting with Config.Strict set and no such call logs a warning saying
// as much.
//
// # Configuration is sealed at boot
//
// Handler, Start, StartWithContext, StartServices and MigrateOnly fix the
// routing table. Everything contributing to it must be configured before then,
// and a call arriving afterwards is refused rather than applied to a server
// whose routes no longer reflect it. There are two ways it is refused, and which
// one you get is not arbitrary:
//
//   - Register, RegisterAggregateExpr, RegisterComputed and RegisterRollup
//     return an error wrapping [ErrRegistrationClosed]. These validate what you
//     pass them — Register alone rejects unscannable models, duplicate names and
//     bad versioning setup — so they return an error regardless, and a late call
//     is one more reason for one. MustRegister is the panicking form, for main().
//
//   - AddService, SetDB, SetStorage, SetKeyProvider, ObserveRequests, Action,
//     AllowPublic, RealtimeDoc and EnableGlobalSearch panic. These only wire
//     something up; there is nothing to validate, so the sole way they can fail
//     is being called in the wrong place — a mistake in main(), fixed once and
//     never seen again, rather than a condition to handle at run time. The panic
//     names the offending call at the moment it is made.
//
// Both are programming errors: neither can be provoked by request input or by
// anything a deployment does differently.
type Server struct {
	cfg          Config
	registry     *Registry
	steps        *defaultSteps    // held so SetDB can patch the adapter after construction
	oasSteps     *oasDefaultSteps // held so cfg pointer stays live for OpenAPI generation
	Pipeline     *Pipeline
	actions      []ActionConfig
	asyncCfg     *AsyncAPIConfig     // non-nil → mount /asyncapi.json (set via RealtimeDoc)
	globalSearch *GlobalSearchConfig // non-nil → mount /search (set via EnableGlobalSearch)
	publicAccess []MiddlewareConfig  // explicit public model/operation scopes
	rollups      []compiledRollup    // maintained aggregate columns (set via RegisterRollup)
	lifecycle    *lifecycle          // supervised services + Server.Go goroutines

	// mu guards listener ownership, router construction, registration sealing,
	// and both the listener-owning and embedded lifecycle states.
	mu      sync.Mutex
	router  http.Handler // built exactly once, on the first Handler() or Start()
	httpSrv *http.Server // published by StartWithContext just before the listener opens
	state   serverState

	// productionValidated records that ValidateProduction has been called, so a
	// server booting under Config.Strict without it can be told (audit DX4).
	productionValidated bool

	exited   chan struct{} // closed when the accepted startup entrypoint returns
	exitOnce sync.Once

	draining     chan struct{} // closed when shutdown begins — see ShuttingDown
	drainingOnce sync.Once
}

// New creates a Server with the given configuration.
// Sensible defaults are applied for any zero-value fields.
func New(cfg Config) *Server {
	cfg.ApplyDefaults()

	reg := newRegistry()
	steps := newDefaultSteps(cfg.DB, reg)
	steps.storage = cfg.FilesConfig.Storage
	setStorageURLPrefix(cfg.FilesConfig.Storage, cfg.PathPrefix)
	steps.keyProvider = cfg.KeyProvider
	steps.keyScope = cfg.FilesConfig.KeyScope
	steps.signedURLTTL = cfg.FilesConfig.SignedURLTTL
	steps.maxUpload = cfg.FilesConfig.MaxUploadBytes
	steps.maxUploadMem = cfg.FilesConfig.MaxUploadMemory
	steps.queryLimits = cfg.QueryLimits
	// ApplyDefaults has already fallen PanicLogger back to Logger, so a caller
	// who set only Logger still sees background panics.
	steps.bg.panicLogger = cfg.PanicLogger
	steps.bg.onPanic = cfg.OnBackgroundPanic

	srv := &Server{
		cfg:       cfg,
		registry:  reg,
		steps:     steps,
		lifecycle: newLifecycle(),
		exited:    make(chan struct{}),
		draining:  make(chan struct{}),
	}

	// The OpenAPI generator must read the Config the server actually serves from —
	// &srv.cfg, not the constructor's copy. Pointing it at the local meant the
	// two-step init (New, then SetStorage/SetDB) updated only the server's copy,
	// so the spec omitted the file and attachment routes the router had mounted
	// (BUG-10). The router and handlers already take &srv.cfg for the same reason.
	srv.oasSteps = newOASDefaultSteps(reg, &srv.cfg)
	srv.Pipeline = newPipeline(steps, srv.oasSteps)
	// After newPipeline, which is what builds it: the generator reads the live
	// pipeline to document each operation's middleware statuses (audit OAS-2).
	srv.oasSteps.pipeline = srv.Pipeline
	return srv
}

// Register adds one or more models to the Server.
// It accepts any of:
//
//	server.Register(User{})
//	server.Register(User{}, ModelConfig{TableName: "members"})
//	server.Register(User{}, Post{}, Comment{})
//	server.Register([]any{User{}, Post{}})
func (c *Server) Register(args ...any) error {
	models, configs, err := flattenArgs(args)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealedLocked() {
		return fmt.Errorf("%w: Register must be called before Start() or Handler()", ErrRegistrationClosed)
	}
	for i, v := range models {
		cfg := ModelConfig{}
		if i < len(configs) {
			cfg = configs[i]
		}
		meta, err := ScanModel(v, cfg)
		if err != nil {
			return err
		}
		if err := c.registry.add(meta); err != nil {
			return err
		}
		if meta.Config.Versioned {
			if err := c.registerVersioningFor(meta); err != nil {
				return fmt.Errorf("versioning setup for %s: %w", meta.Name, err)
			}
		}
		// Register any per-model middleware supplied in ModelConfig.Middleware.
		if m := cfg.Middleware; m != nil {
			for _, mw := range m.Auth {
				c.Pipeline.Auth.Register(mw, ForModel(meta.Name))
			}
			for _, mw := range m.Deserialize {
				c.Pipeline.Deserialize.Register(mw, ForModel(meta.Name))
			}
			for _, mw := range m.Validate {
				c.Pipeline.Validate.Register(mw, ForModel(meta.Name))
			}
			for _, mw := range m.Service {
				c.Pipeline.Service.Register(mw, ForModel(meta.Name))
			}
			for _, mw := range m.DB {
				c.Pipeline.DB.Register(mw, ForModel(meta.Name))
			}
			for _, mw := range m.Response {
				c.Pipeline.Response.Register(mw, ForModel(meta.Name))
			}
		}
	}
	return nil
}

// MustRegister calls Register and panics on error.
// Intended for use in package-level init or main().
func (c *Server) MustRegister(args ...any) {
	if err := c.Register(args...); err != nil {
		panic(fmt.Sprintf("maniflex: Register failed: %v", err))
	}
}

// AddService registers a long-lived background Service supervised by the
// server. Services start after migration and DB-ready, in registration order,
// before the HTTP listener opens, and stop in reverse order during graceful
// shutdown (before the background-goroutine drain). A Start error aborts boot.
//
// Must be called before Start, StartWithContext, or StartServices; a late call
// panics, since the service would otherwise never be started. See [Server] for why this panics where Register returns an error.
// The guard is deliberately narrower than the one on the route contributors: a
// Service adds no routes, so Handler alone does not close the window.
//
//	server.AddService(pool)                          // a custom Service
//	server.AddService(maniflex.ServiceFunc(startFn)) // adapter for a bare func
func (c *Server) AddService(s Service) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != serverNew {
		panic("maniflex: AddService must be called before Start()")
	}
	c.lifecycle.add(s)
}

// warnProductionUnvalidated points an operator at ValidateProduction when they
// have declared production intent and not run it.
//
// Config.Strict is the signal. It defaults to false and its own doc says to turn
// it on in CI and staging, so setting it is a deliberate choice that a developer
// on defaults never makes — which is what keeps this quiet where the audit is
// deliberately not wanted (audit DX4).
//
// A warning, not a strict issue: issues.addStrict would fail the boot and so
// make ValidateProduction mandatory under Strict. That is a different and
// breaking decision, and one Strict rules out for itself — it gates warnings
// about things a reasonable application might mean, where ValidateProduction is
// opinionated about migration and query limits.
func (c *Server) warnProductionUnvalidated() {
	if !c.cfg.Strict || c.productionValidated {
		return
	}
	c.cfg.logger().Warn("Config.Strict is set but Server.ValidateProduction was never called, "+
		"so the production audit did not run: strict startup validation checks a subset, and "+
		"bounded query work, disabled runtime migration and an explicit access decision on "+
		"every mounted route go unchecked",
		slog.String("hint", "call server.ValidateProduction() after registering models, "+
			"middleware and actions, and before Start or Handler"))
}

// sealedLocked reports whether the routing table is fixed or a boot that will
// fix it is under way. The caller must hold c.mu so checking the window and
// mutating a route/spec contributor are one atomic operation.
func (c *Server) sealedLocked() bool {
	return c.state != serverNew || c.router != nil
}

// Go runs fn on an application-scoped goroutine that the server drains during
// graceful shutdown — the same lifecycle as ctx.GoBackground, but tied to the
// server rather than a single request. The ctx passed to fn is cancelled when
// shutdown begins, so a long-running loop (e.g. a periodic reconciler) returns
// on ctx.Done() and is then waited on, bounded by Config.ShutdownTimeout.
//
// fn starts immediately, not at Start, and is drained however the server ends —
// including a boot that fails (a migration error, a service that would not start,
// a port already in use), so it is never abandoned mid-write.
//
//	server.Go(func(ctx context.Context) {
//	    t := time.NewTicker(time.Minute)
//	    defer t.Stop()
//	    for {
//	        select {
//	        case <-ctx.Done():
//	            return
//	        case <-t.C:
//	            reconcile(ctx)
//	        }
//	    }
//	})
func (c *Server) Go(fn func(context.Context)) {
	c.lifecycle.goRoutine(&c.cfg, fn)
}

// Start performs auto-migration (if enabled), starts the HTTP server, and
// listens for SIGINT or SIGTERM. When a signal arrives it initiates a graceful
// shutdown: in-flight requests are given up to Config.ShutdownTimeout to
// complete before the server closes. Start returns nil if shutdown completes
// cleanly, or an error if the shutdown context expires or startup fails.
//
// Call [Server.ValidateProduction] before this to audit the configured server
// for production-dangerous defaults; it is opt-in, so nothing runs it for you.
//
// Start is the correct entry point for production. It is equivalent to:
//
//	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
//	defer stop()
//	server.StartWithContext(ctx)
func (c *Server) Start() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return c.StartWithContext(ctx)
}

// StartServices starts the application lifecycle without opening an HTTP
// listener. It is the embedded-server counterpart to Start: it validates and
// seals the router, runs OnStart, then starts registered services in order.
//
// Handler does not migrate. An embedding application that uses framework
// migration should call MigrateOnly before StartServices, then mount Handler in
// its own http.Server. During shutdown, stop the owner http.Server first so no
// request can add background work, then call Server.Shutdown to stop services
// and drain Server.Go and ctx.GoBackground work.
//
// Only one startup mode may own a Server. Calls while Start, StartWithContext,
// or StartServices is active return ErrAlreadyStarted; calls after shutdown or
// a failed startup return ErrStopped.
func (c *Server) StartServices() error {
	if err := c.beginServicesStart(); err != nil {
		return err
	}
	defer c.markExited()

	if _, err := c.handler(); err != nil {
		c.abortGoroutines()
		c.finishServicesStart(err)
		return err
	}
	if err := c.lifecycle.start(&c.cfg); err != nil {
		c.abortGoroutines()
		c.finishServicesStart(err)
		return err
	}
	if c.publishServices() {
		return nil
	}

	// Shutdown arrived while a service was starting. Startup owns teardown so
	// Shutdown cannot stop underneath a Service.Start still bringing work up.
	stopCtx, cancel := context.WithTimeout(context.Background(), c.cfg.ShutdownTimeout)
	c.stopAndDrain(stopCtx)
	cancel()
	c.finishServicesStart(nil)
	return nil
}

// MigrateOnly runs auto-migration (if enabled in Config) and returns without
// starting the HTTP server. Use this for the Kubernetes init-container pattern
// where migrations run as a separate, single-shot process before the main
// server replicas start serving traffic:
//
//	if os.Getenv("MIGRATE_ONLY") == "1" {
//	    log.Fatal(server.MigrateOnly(ctx))
//	}
//	log.Fatal(server.Start())
//
// Config.DisableAutoMigrate does not apply here. It suppresses the migration
// Start runs as a side effect of booting; MigrateOnly is the explicit call, and
// the pattern above is exactly the case where one process must migrate while
// the replicas it precedes must not. Use Handler or StartServices to validate
// and seal a configuration without touching schema.
//
// MigrateOnly first validates and seals the complete router and middleware
// configuration, exactly as Start does before migration. Register all models,
// actions, and middleware before calling it. A validation error is returned
// before any adapter's AutoMigrate method can alter schema.
func (c *Server) MigrateOnly(ctx context.Context) error {
	if _, err := c.handler(); err != nil {
		return err
	}
	return c.migrate(ctx, explicitMigration)
}

// migrateTrigger distinguishes the two ways schema work is reached.
type migrateTrigger int

const (
	// autoMigration is the migration Start runs as a side effect of booting.
	// Config.DisableAutoMigrate suppresses it.
	autoMigration migrateTrigger = iota
	// explicitMigration is MigrateOnly: the caller asked for schema work by
	// name, so a flag that disables *automatic* migration does not apply. The
	// two were conflated until this split, which made the documented
	// init-container pattern a silent no-op under the production posture
	// ValidateProduction requires (it mandates DisableAutoMigrate).
	explicitMigration
)

// migrate validates DB adapters, wires the framework logger into each, and
// runs AutoMigrate when enabled. Shared by Start* and MigrateOnly.
//
// With per-model adapter routing (ModelConfig.Adapter), models can be split
// across multiple DBs. Each distinct adapter is called once with a filtered
// registry view exposing only the models routed to it. Config.DB serves the
// models with no override; it may be nil when every model has its own adapter.
func (c *Server) migrate(ctx context.Context, trigger migrateTrigger) error {
	groups, err := c.adapterGroups()
	if err != nil {
		return err
	}
	// No groups means no models are registered yet — there is nothing to
	// migrate or wire. This is a valid state: the smallest possible app only
	// serves /health and an empty OpenAPI document. A genuine missing-adapter
	// misconfiguration (models registered with no Config.DB and no per-model
	// adapter) is caught inside adapterGroups with a message naming the
	// offending models, so reaching here with zero groups is benign.
	if len(groups) == 0 {
		return nil
	}

	logger := c.cfg.logger()
	for _, g := range groups {
		if ls, ok := g.adapter.(loggerSetter); ok {
			ls.SetLogger(logger)
		}
	}

	if trigger == autoMigration && c.cfg.DisableAutoMigrate {
		return nil
	}

	for _, g := range groups {
		logger.Info("[maniflex] running auto-migration",
			slog.Int("models", len(g.models)))
		view := newFilteredRegistry(c.registry, g.models)
		if err := g.adapter.AutoMigrate(ctx, view); err != nil {
			return fmt.Errorf("maniflex: auto-migration failed: %w", err)
		}
	}
	logger.Info("[maniflex] migration complete")
	return nil
}

// adapterGroup pairs an adapter with the set of model names routed to it.
type adapterGroup struct {
	adapter DBAdapter
	models  []string // model names, in registration order
}

// adapterGroups groups registered models by their resolved adapter.
// Models with no per-model override resolve to Config.DB. An entry is omitted
// when its adapter is nil — so if Config.DB is nil and every model has its own
// adapter, only the per-model groups are returned.
//
// Returns an error if any model resolves to a nil adapter (no global and no
// per-model override) since that model cannot serve requests.
func (c *Server) adapterGroups() ([]adapterGroup, error) {
	models := c.registry.All()
	// Pointer-identity grouping; preserve discovery order so the first model
	// encountered defines the slot ordering.
	type slot struct {
		adapter DBAdapter
		models  []string
	}
	order := []DBAdapter{}
	byPtr := map[DBAdapter]*slot{}
	put := func(a DBAdapter, name string) {
		if s, ok := byPtr[a]; ok {
			s.models = append(s.models, name)
			return
		}
		s := &slot{adapter: a, models: []string{name}}
		byPtr[a] = s
		order = append(order, a)
	}

	var unrouted []string
	for _, m := range models {
		if m.Adapter != nil {
			put(m.Adapter, m.Name)
			continue
		}
		unrouted = append(unrouted, m.Name)
	}
	if len(unrouted) > 0 {
		if c.cfg.DB == nil {
			return nil, fmt.Errorf(
				"maniflex: no database adapter configured for model(s) %v "+
					"(set Config.DB or ModelConfig.Adapter)", unrouted)
		}
		for _, name := range unrouted {
			put(c.cfg.DB, name)
		}
	}

	out := make([]adapterGroup, 0, len(order))
	for _, a := range order {
		s := byPtr[a]
		out = append(out, adapterGroup{adapter: s.adapter, models: s.models})
	}
	return out, nil
}

// StartWithContext is like Start but uses the provided context to drive
// shutdown instead of OS signals. The server runs until ctx is cancelled, then
// performs a graceful shutdown with a fresh timeout context derived from
// Config.ShutdownTimeout.
//
// This variant is useful when:
//   - The caller manages its own signal handling.
//   - The server must shut down in response to application-level events.
//   - Tests need to stop the server without sending a real OS signal.
//
// Call [Server.ValidateProduction] before this to audit the configured server
// for production-dangerous defaults; it is opt-in, so nothing runs it for you.
//
// Example:
//
//	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
//	defer cancel()
//	server.StartWithContext(ctx) // server stops after 5 minutes
func (c *Server) StartWithContext(ctx context.Context) (returnErr error) {
	if err := c.beginStart(); err != nil {
		return err
	}
	defer func() {
		c.finishStart(returnErr)
		c.markExited()
	}()

	// Validate and assemble the router FIRST, before anything with a side effect
	// (10.1). This used to happen at the Handler call below, after migrating and
	// after starting services — so a misconfigured application discovered it only
	// once the schema had already been altered. A configuration error should cost
	// nothing to find. It is cached, so the Handler call below is a lookup.
	handler, err := c.handler()
	if err != nil {
		c.abortGoroutines()
		return err
	}

	if err := c.migrate(ctx, autoMigration); err != nil {
		c.abortGoroutines()
		return err
	}

	// Boot the application lifecycle: OnStart hook then supervised services, in
	// registration order. A failure here aborts boot like a failed migration —
	// services that already started are rolled back inside lifecycle.start.
	if err := c.lifecycle.start(&c.cfg); err != nil {
		c.abortGoroutines()
		return err
	}

	addr := fmt.Sprintf(":%d", c.cfg.Port)
	srv, ok := c.publishListener(addr, handler)
	if !ok {
		// A Shutdown landed while we were migrating or starting services. It has
		// countermanded the boot rather than racing it, so open no listener; the
		// teardown is ours to run, since a Shutdown that stopped services from the
		// outside could do so underneath a lifecycle.start still bringing them up.
		c.cfg.logger().Info("[maniflex] shutdown requested during boot — the listener was never opened")
		stopCtx, stopCancel := context.WithTimeout(context.Background(), c.cfg.ShutdownTimeout)
		c.stopAndDrain(stopCtx)
		stopCancel()
		return nil
	}

	// Start listening in a background goroutine so we can block on ctx here.
	serveErr := make(chan error, 1)
	go func() {
		c.cfg.logger().Info("[maniflex] listening", slog.String("addr", addr), slog.String("prefix", c.cfg.PathPrefix))
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
		close(serveErr)
	}()

	// Block until the context is cancelled (signal received or caller cancelled)
	// or the server fails to start at all.
	select {
	case err := <-serveErr:
		if err != nil {
			// The server failed before we ever got a shutdown signal (port in
			// use, …). Boot did complete, so run the same teardown the graceful
			// path runs — services stopped, then Server.Go loops and in-flight
			// background writes drained — in a ShutdownTimeout window of its own,
			// since no drain is in progress to share one with. Stopping without
			// draining would cancel those goroutines and walk away mid-write,
			// which is the truncation the drain exists to prevent.
			stopCtx, stopCancel := context.WithTimeout(context.Background(), c.cfg.ShutdownTimeout)
			c.stopAndDrain(stopCtx)
			stopCancel()
			return fmt.Errorf("maniflex: server error: %w", err)
		}
		// Closed without an error means Shutdown() was called explicitly while we
		// were serving. It owns the teardown and its budget — tearing down here
		// too would race it for the once-only lifecycle.stop and could hand the
		// services a fresh full-length window instead of the caller's deadline.
		return nil

	case <-ctx.Done():
		c.cfg.logger().Info("[maniflex] shutdown signal received — draining",
			slog.Duration("timeout", c.cfg.ShutdownTimeout))
	}

	// Give the whole graceful path a single bounded window.
	c.markStopping()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), c.cfg.ShutdownTimeout)
	defer cancel()
	return c.gracefulShutdown(shutdownCtx)
}

// beginStart atomically claims the one permitted start. Checking then setting
// under the same lock prevents two concurrent callers from both validating,
// migrating, starting services, and publishing competing listeners.
func (c *Server) beginStart() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.state {
	case serverNew:
		c.state = serverStarting
		return nil
	case serverStarting, serverRunning, serverServicesStarting, serverServicesRunning:
		return ErrAlreadyStarted
	default:
		return ErrStopped
	}
}

func (c *Server) beginServicesStart() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.state {
	case serverNew:
		c.state = serverServicesStarting
		return nil
	case serverStarting, serverRunning, serverServicesStarting, serverServicesRunning:
		return ErrAlreadyStarted
	default:
		return ErrStopped
	}
}

func (c *Server) publishServices() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != serverServicesStarting {
		return false
	}
	c.state = serverServicesRunning
	return true
}

func (c *Server) finishServicesStart(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.state = serverFailed
	} else {
		c.state = serverStopped
	}
}

// markStopping makes the terminal direction visible before graceful shutdown
// begins, so a concurrent Start gets ErrStopped rather than claiming a restart.
func (c *Server) markStopping() {
	c.markDraining()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == serverStarting || c.state == serverRunning ||
		c.state == serverServicesStarting || c.state == serverServicesRunning {
		c.state = serverStopping
	}
}

// markDraining closes the ShuttingDown channel, at most once.
//
// It is deliberately not under c.mu: ShuttingDown is read from request handlers,
// and a shutdown that has to take the server's lock to announce itself would
// serialise every one of them behind it.
func (c *Server) markDraining() {
	c.drainingOnce.Do(func() { close(c.draining) })
}

// ShuttingDown returns a channel closed when the server begins shutting down,
// before it starts waiting for in-flight requests.
//
// It exists for handlers that would otherwise never return on their own — a
// Server-Sent Events stream, a WebSocket pump, a long poll. http.Server.Shutdown
// waits for every in-flight request and does not cancel their contexts, so such
// a handler holds the whole drain open; and because Service.Stop and OnShutdown
// run after that drain, whatever would have closed those streams does not run
// until the budget is already spent. The realtime hub is the case in point: the
// documented wiring calls Hub.Shutdown from Service.Stop, so the drain waits on
// the very connections that Stop was going to close (audit HTTP-6).
//
// Select on it alongside the request context and return when either fires:
//
//	for {
//	    select {
//	    case <-r.Context().Done():   // this client went away
//	        return
//	    case <-server.ShuttingDown(): // the server is going away
//	        return
//	    case ev := <-events:
//	        writeEvent(w, ev)
//	    }
//	}
//
// Nothing is cancelled by this: a handler that ignores it behaves exactly as
// before, and keeps the whole ShutdownTimeout to finish in. Returning promptly
// is what leaves the rest of the budget for Service.Stop, OnShutdown, the
// Server.Go drain and in-flight ctx.GoBackground writes.
//
// Inside the pipeline, ServerContext.ShuttingDown reaches the same channel.
//
// It is closed once and never reopened, so a server that has shut down keeps
// reporting so. Reading it before shutdown blocks, which is what makes it usable
// in a select.
func (c *Server) ShuttingDown() <-chan struct{} { return c.draining }

// finishStart records the terminal result of the one accepted start.
func (c *Server) finishStart(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.httpSrv = nil
	if err != nil {
		c.state = serverFailed
	} else {
		c.state = serverStopped
	}
}

// readinessPhase collapses the start-state machine into the three answers the
// readiness endpoint gives before it looks at any dependency.
//
// serverNew is deliberately "serving": it is the state a Handler-only embedding
// stays in for its whole life, since the caller owns the listener and never
// tells the framework that serving has begun. Reporting it as starting would
// leave every embedded deployment permanently not-ready.
func (c *Server) readinessPhase() readinessPhase {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.state {
	case serverStarting, serverServicesStarting:
		return phaseStarting
	case serverStopping, serverStopped, serverFailed:
		return phaseStopping
	default: // serverNew, serverRunning, serverServicesRunning
		return phaseServing
	}
}

// markExited releases a Shutdown waiting for StartWithContext or StartServices
// to finish bringing work up or tearing it back down.
func (c *Server) markExited() {
	c.exitOnce.Do(func() { close(c.exited) })
}

// publishListener installs the http.Server under the same lock Shutdown reads it
// with, and reports false if a Shutdown got there first.
//
// The two must be ordered against each other or the listener escapes: Shutdown
// read httpSrv with no lock, found the nil it holds for the whole boot window,
// concluded the server was not running and returned — while boot carried on behind
// it and opened the socket. The common `go srv.Start(); …; srv.Shutdown(ctx)` then
// left a bound port for the life of the process (DX-3).
func (c *Server) publishListener(addr string, h http.Handler) (*http.Server, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != serverStarting {
		return nil, false
	}
	c.httpSrv = newHTTPServer(addr, h, &c.cfg)
	c.state = serverRunning
	return c.httpSrv, true
}

// httpServer reads the published listener, nil until StartWithContext opens one.
func (c *Server) httpServer() *http.Server {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.httpSrv
}

// newHTTPServer builds the http.Server the framework owns, carrying the timeouts
// from Config. net/http sets none of these by itself, which is what makes an
// out-of-the-box Go server answer slowloris by holding the connection open
// forever — so the framework, which owns this struct, supplies the defensive ones
// (see Config.ReadHeaderTimeout / IdleTimeout).
//
// A negative value in Config means "disable": it maps to the zero the http.Server
// reads as unbounded. That distinction is why the defaults live in ApplyDefaults
// (where zero still means "unset") rather than here.
func newHTTPServer(addr string, h http.Handler, cfg *Config) *http.Server {
	unbounded := func(d time.Duration) time.Duration {
		if d < 0 {
			return 0
		}
		return d
	}
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: unbounded(cfg.ReadHeaderTimeout),
		IdleTimeout:       unbounded(cfg.IdleTimeout),
		ReadTimeout:       unbounded(cfg.ReadTimeout),
		WriteTimeout:      unbounded(cfg.WriteTimeout),
	}
}

// gracefulShutdown runs the ordered shutdown sequence, bounded by ctx:
// http.Shutdown (drain in-flight requests) → Service.Stop in reverse order +
// OnShutdown hook → drain Server.Go and ctx.GoBackground goroutines. It is the
// shared path behind both the signal/context route in StartWithContext and the
// explicit Shutdown method, so the order holds however shutdown is triggered.
func (c *Server) gracefulShutdown(ctx context.Context) error {
	var firstErr error

	// 0. Announce it, before anything waits. srv.Shutdown below blocks on every
	// in-flight request and does not cancel their contexts, so a stream that is
	// never told to wind down holds the whole budget — and the Service.Stop that
	// would have closed it runs in step 2, after that budget is gone. Handlers
	// watching ShuttingDown return here instead (audit HTTP-6).
	c.markDraining()

	// 1. Stop accepting new connections; let in-flight requests finish.
	if srv := c.httpServer(); srv != nil {
		if err := srv.Shutdown(ctx); err != nil {
			firstErr = fmt.Errorf("maniflex: graceful shutdown failed: %w", err)
		}
	}

	// 2-3. Stop the lifecycle and drain what it spawned, on the remaining budget.
	c.stopAndDrain(ctx)

	if firstErr == nil {
		c.cfg.logger().Info("[maniflex] shutdown complete")
	}
	return firstErr
}

// stopAndDrain is the non-HTTP half of shutdown, shared by the graceful path and
// by the boot-failure path in StartWithContext — a server that never got to serve
// still has to put down everything boot brought up.
//
// It cancels the lifecycle context (loops wind down), stops services in reverse
// order and runs the OnShutdown hook — all idempotent — and then drains the
// application-scoped Server.Go goroutines and the per-request ctx.GoBackground
// writes still in flight. Roadmap §11B.6: pre-fix those background writes used
// context.Background() and could be killed mid-write by the process exit; now
// they are tracked and waited on.
//
// Every phase runs on the caller's ctx — the one shutdown budget (BUG-11).
func (c *Server) stopAndDrain(ctx context.Context) {
	c.lifecycle.stop(ctx, &c.cfg)

	if !c.lifecycle.drain(ctx) {
		c.cfg.logger().Warn("[maniflex] shutdown: Server.Go goroutines did not complete")
	}
	if dropped := c.steps.bg.Wait(ctx); dropped > 0 {
		c.cfg.logger().Warn("[maniflex] shutdown: background writes did not complete",
			slog.Int64("in_flight", dropped))
	}
}

// cancelAndDrain shuts down framework goroutines when the application
// lifecycle itself was never started, as in a Handler-only embedding. It must
// not call Service.Stop or OnShutdown because their matching start phases did
// not run.
func (c *Server) cancelAndDrain(ctx context.Context, reason string) {
	c.lifecycle.cancel()
	if !c.lifecycle.drain(ctx) {
		c.cfg.logger().Warn("[maniflex] " + reason + ": Server.Go goroutines did not complete")
	}
	if dropped := c.steps.bg.Wait(ctx); dropped > 0 {
		c.cfg.logger().Warn("[maniflex] "+reason+": background writes did not complete",
			slog.Int64("in_flight", dropped))
	}
}

// abortGoroutines tears down after a boot that failed before any service came up
// — a failed migration, or a service whose Start returned an error (lifecycle.start
// has already rolled back the ones before it, in its own window).
//
// It cancels the lifecycle context and waits, but does not stop services or run
// the OnShutdown hook: nothing is running to stop, and a hook symmetric with an
// OnStart that failed (or never ran) is not owed. What it does reach are the
// Server.Go loops — those spawn the moment Go is called, not at Start, so a boot
// that aborts early would otherwise return with them still running, never even
// cancelled.
func (c *Server) abortGoroutines() {
	ctx, cancel := context.WithTimeout(context.Background(), c.cfg.ShutdownTimeout)
	defer cancel()

	c.lifecycle.cancel()
	if !c.lifecycle.drain(ctx) {
		c.cfg.logger().Warn("[maniflex] boot aborted: Server.Go goroutines did not complete")
	}
	if dropped := c.steps.bg.Wait(ctx); dropped > 0 {
		c.cfg.logger().Warn("[maniflex] boot aborted: background writes did not complete",
			slog.Int64("in_flight", dropped))
	}
}

// Shutdown initiates a graceful shutdown bounded by the provided context. When
// Maniflex owns the listener it waits for in-flight requests and tracked
// background goroutines (audit writes, cache invalidations). An embedding must
// first drain its own http.Server; Shutdown then drains framework goroutines
// without running services or hooks that were never started. Call StartServices
// to opt an embedded server into those lifecycle phases.
//
// It is safe to call from another goroutine at any point in the server's life,
// including while it is still booting — the usual shape in a test:
//
//	go func() { _ = server.Start() }()
//	...
//	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
//	defer cancel()
//	server.Shutdown(ctx)
//
// A Shutdown that arrives during boot (migration, or a service still starting)
// countermands it: the listener is never opened, Start unwinds what it had brought
// up and returns nil, and Shutdown waits for that to finish before returning.
//
// It is terminal, not a pause: once called, a Start that has not yet opened the
// listener will not open one, whether it is already booting or has yet to be
// called. A Server is not restartable.
func (c *Server) Shutdown(ctx context.Context) error {
	// Announced before the state lock and before anything waits on a request:
	// a stream watching ShuttingDown has to hear about this while there is still
	// budget for it to matter. Idempotent, so the signal path reaching here
	// through markStopping first is fine.
	c.markDraining()

	c.mu.Lock()
	srv := c.httpSrv
	booting := false
	stopLifecycle := false
	drainOnly := false
	switch c.state {
	case serverNew:
		c.state = serverStopped
		drainOnly = true
	case serverStarting:
		c.state = serverStopping
		booting = true
	case serverRunning:
		c.state = serverStopping
	case serverServicesStarting:
		c.state = serverStopping
		booting = true
	case serverServicesRunning:
		c.state = serverStopping
		stopLifecycle = true
	case serverStopping:
		if srv == nil {
			select {
			case <-c.exited:
				stopLifecycle = true
			default:
				booting = true
			}
		}
	case serverStopped, serverFailed:
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()

	if drainOnly {
		c.cancelAndDrain(ctx, "shutdown")
		return nil
	}
	if srv != nil || stopLifecycle {
		err := c.gracefulShutdown(ctx)
		c.mu.Lock()
		if err != nil {
			c.state = serverFailed
		} else if c.state == serverStopping {
			c.state = serverStopped
		}
		c.mu.Unlock()
		return err
	}
	// Started, but the listener is not up yet: boot is inside migration or service
	// start. Tearing down from here would race it — stopping services underneath a
	// lifecycle.start that is still bringing them up leaks whatever it starts after
	// us. The stopping state we just set makes boot abort instead of listening
	// and unwind itself, so wait for it, on the caller's budget.
	if booting {
		select {
		case <-c.exited:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// Handler returns the underlying http.Handler without starting the server.
// Useful for testing or embedding into an existing HTTP mux.
//
// Unlike Start, Handler does NOT run auto-migration — call Start, MigrateOnly,
// or the adapter's AutoMigrate first, or requests will fail against missing tables.
//
// Handler also does not start registered services or OnStart. Embeddings that
// use them must call StartServices before serving and call Shutdown after their
// owning http.Server has drained.
//
// The router is built on the first call and reused thereafter. Concurrent callers
// block until it is built rather than each building one of their own: the build
// resolves many-to-many relations by writing back to the registry, so two of them
// at once raced over shared model metadata.
//
// Call [Server.ValidateProduction] before this to audit the configured server
// for production-dangerous defaults; it is opt-in, so nothing runs it for you.
func (c *Server) Handler() http.Handler {
	h, err := c.handler()
	if err != nil {
		// Handler has no error return, so a misconfiguration can only be raised
		// this way. StartWithContext calls the error-returning form instead, and
		// does so before migrating — see there.
		panic(err.Error())
	}
	return h
}

// handler is Handler's error-returning form: it validates the assembled registry
// and builds the router once.
//
// The split exists because callers want different things from the same failure.
// Handler has no error channel and must panic; StartServices, StartWithContext,
// and MigrateOnly return the error, and the migration paths need to fail before
// an adapter can alter schema.
func (c *Server) handler() (http.Handler, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.router == nil {
		// Auto-register file cleanup middleware for models with file fields.
		// Before validation so the middleware it adds is validated too.
		if c.cfg.FilesConfig.Storage != nil {
			c.registerFileCleanup()
		}
		// Every whole-registry check, reported together (10.1).
		if err := c.validateRegistry(); err != nil {
			return nil, err
		}
		// Legal-but-costly encryption configuration. After validation, so a
		// server that is about to be refused does not also get advice.
		warnBlindIndexFallback(c.registry, &c.cfg, c.cfg.logger())
		warnUninferableSchemas(c.registry, &c.cfg, c.cfg.logger())
		warnUnsignedFileACL(c.registry, &c.cfg, c.cfg.logger())
		warnReplaceDropsRedaction(c.registry, c.Pipeline, c.cfg.logger())
		warnUnscopedGlobalSearch(c.registry, c.Pipeline, c.globalSearch, &c.cfg, c.cfg.logger())
		c.warnProductionUnvalidated()
		// Close the registration window — after this the composed chains are cached
		// per (model, operation) instead of rebuilt six times per request, so the
		// middleware set must stop changing. Last, because the file-cleanup hooks
		// above register middleware of their own (PERF-2).
		c.Pipeline.freeze()
		// Hand the shutdown signal to the steps so every ServerContext built from
		// them can offer ctx.ShuttingDown().
		c.steps.draining = c.draining
		h := newHandlers(c.Pipeline, c.steps, &c.cfg)
		h.globalSearch = c.globalSearch
		c.router = buildRouter(&c.cfg, c.registry, h, c.Pipeline, c.cfg.logger(), c.actions, c.asyncCfg, c.readinessPhase)
	}
	return c.router, nil
}

// registerFileCleanup auto-registers Before-DB and After-DB middleware for
// every hard-delete model that has file fields with auto_delete enabled.
// Soft-delete models are skipped because the record (and its files) can be
// restored. The After-DB middleware deletes files asynchronously in a
// goroutine so it never blocks the HTTP response.
func (c *Server) registerFileCleanup() {
	for _, meta := range c.registry.All() {
		if !meta.HasFileFields() {
			continue
		}
		// Soft-delete models: files persist because the record can be restored.
		if meta.SoftDelete.Enabled {
			continue
		}

		// Collect fields that need auto-delete
		var autoDeleteFields []FieldMeta
		for _, f := range meta.FileFields() {
			if f.Tags.AutoDelete {
				autoDeleteFields = append(autoDeleteFields, f)
			}
		}
		if len(autoDeleteFields) == 0 {
			continue
		}

		modelName := meta.Name
		storage := c.cfg.FilesConfig.Storage

		// Before-DB: capture old file keys before the record is deleted
		captureOldKeys := func(ctx *ServerContext, next func() error) error {
			if ctx.ResourceID == "" {
				return next()
			}
			adapter := ctx.Model.ResolveAdapter(c.steps.adapter)
			if adapter == nil {
				return next()
			}
			existingRec, err := adapter.FindByID(ctx.Ctx, ctx.Model, ctx.ResourceID,
				&QueryParams{Limit: 1, Page: 1})
			if err != nil {
				return next() // can't fetch — skip cleanup, not critical
			}
			existing := recordToMap(ctx.Model, existingRec)
			// A flat key list, not one key per field: a maniflex.FileKeys column
			// holds many, so keying by column name could only ever carry the last
			// of them and would leak the rest.
			var keys []string
			for _, ff := range autoDeleteFields {
				keys = append(keys, fileKeysOfColumn(existing[ff.Tags.DBName])...)
			}
			ctx.Set("__file_old_keys", keys)
			return next()
		}

		// After-DB: delete old files asynchronously
		deleteOldFiles := func(ctx *ServerContext, next func() error) error {
			if err := next(); err != nil {
				return err
			}
			// Only proceed if DB delete succeeded
			if ctx.Response != nil && ctx.Response.StatusCode >= 400 {
				return nil
			}
			oldKeys, _ := ctx.Get("__file_old_keys")
			if keys, ok := oldKeys.([]string); ok {
				ctx.GoBackground(func(bgCtx context.Context) {
					for _, key := range keys {
						if key != "" {
							// ErrFileNotFound is not a failure here — the file
							// was already gone (concurrent cleanup, manual
							// removal). Only log unexpected errors.
							if err := storage.Delete(bgCtx, key); err != nil && !errors.Is(err, ErrFileNotFound) {
								ctx.Logger().Warn("file-cleanup: storage delete failed",
									slog.String("key", key),
									slog.String("error", err.Error()))
							}
						}
					}
				})
			}
			return nil
		}

		c.Pipeline.DB.Register(captureOldKeys,
			ForModel(modelName),
			ForOperation(OpDelete),
			AtPosition(Before),
			WithName("file-cleanup-capture"),
		)
		c.Pipeline.DB.Register(deleteOldFiles,
			ForModel(modelName),
			ForOperation(OpDelete),
			AtPosition(After),
			WithName("file-cleanup-delete"),
		)
	}
}

// Registry returns the read-only model registry.
func (c *Server) Registry() RegistryAccessor {
	return c.registry
}

// PathPrefix returns the configured route prefix (e.g. "/api"). Satellite
// packages such as maniflex/admin use it to address the generated API in-process.
func (c *Server) PathPrefix() string {
	return c.cfg.PathPrefix
}

// DB returns the configured database adapter. It is used by packages such as
// jobs/maniflex that need to write directly to the database outside the HTTP
// pipeline (e.g. StatusSink.Transition called from a background worker).
func (c *Server) DB() DBAdapter {
	return c.cfg.DB
}

// SetStorage injects or replaces the file storage backend after construction.
// This allows the two-step init pattern (analogous to SetDB). It must be called
// before Handler, Start, StartServices, or MigrateOnly seals the server; a late
// call panics rather than leaving the fixed routes inconsistent with the active
// storage backend. See [Server] for why this panics where Register returns an error.
//
//	server := maniflex.New(maniflex.Config{...})
//	fs, _ := storage.NewLocalStorage("./uploads")
//	server.SetStorage(fs)
func (c *Server) SetStorage(fs FileStorage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealedLocked() {
		panic("maniflex: SetStorage must be called before Start() or Handler()")
	}
	c.cfg.FilesConfig.Storage = fs
	c.steps.storage = fs
	setStorageURLPrefix(fs, c.cfg.PathPrefix)
}

// setStorageURLPrefix tells a backend whose links lead back to this server, as
// storage.LocalStorage's do, where its /files route is.
func setStorageURLPrefix(fs FileStorage, prefix string) {
	if s, ok := fs.(interface{ SetURLPrefix(string) }); ok {
		s.SetURLPrefix(prefix)
	}
}

// SetKeyProvider injects or replaces the KeyProvider after construction.
// This allows the two-step init pattern. It must be called before Handler,
// Start, StartServices, or MigrateOnly seals the server; a late call panics.
// See [Server] for why this panics where Register returns an error.
//
//	server := maniflex.New(maniflex.Config{...})
//	server.SetKeyProvider(&encryption.EnvKeyProvider{Prefix: "MYAPP_KEY"})
func (c *Server) SetKeyProvider(kp KeyProvider) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealedLocked() {
		panic("maniflex: SetKeyProvider must be called before Start() or Handler()")
	}
	c.cfg.KeyProvider = kp
	c.steps.keyProvider = kp
}

// KeyProvider returns the configured KeyProvider (nil if none). Use it to wire a
// background ServerContext for typed access to encrypted models:
//
//	bg := maniflex.NewBackground(ctx, srv.DB(), srv.Registry())
//	bg.SetKeyProvider(srv.KeyProvider())
func (c *Server) KeyProvider() KeyProvider { return c.cfg.KeyProvider }

// SetDB injects or replaces the database adapter after construction.
// This allows the two-step init pattern. It must be called before Handler,
// Start, StartServices, or MigrateOnly seals the server; a late call panics.
// See [Server] for why this panics where Register returns an error.
//
// The server borrows the adapter, it does not own it: shutdown never calls
// Close, so the pool stays usable by a jobs queue or your own queries. Close it
// yourself once Start (or Shutdown) has returned — earlier pulls the pool out
// from under in-flight background writes.
//
//	server := maniflex.New(maniflex.Config{...})
//	server.MustRegister(User{}, Post{})
//	db, _ := sqlite.Open(":memory:", server.Registry())
//	server.SetDB(db)
//	server.Start()
func (c *Server) SetDB(db DBAdapter) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealedLocked() {
		panic("maniflex: SetDB must be called before Start() or Handler()")
	}
	c.cfg.DB = db
	c.steps.adapter = db
}

// ObserveRequests registers router-level request observers. It must be called
// before Handler, Start, StartServices, or MigrateOnly seals the server; a late
// call panics, because the observers would never be wrapped around the routes
// already built. See [Server] for why this panics where Register returns an error.
//
//	server.ObserveRequests(
//	    response.Logging(slog.Default()),
//	    response.Metrics(collector),
//	)
func (c *Server) ObserveRequests(observers ...RequestObserver) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealedLocked() {
		panic("maniflex: ObserveRequests must be called before Start() or Handler()")
	}
	for i, observer := range observers {
		if observer == nil {
			panic(fmt.Sprintf("maniflex: ObserveRequests observer %d must not be nil", i))
		}
	}
	c.cfg.RequestObservers = append(c.cfg.RequestObservers, observers...)
}

// Action registers a custom HTTP endpoint that participates in the Auth and
// Response pipeline steps. Deserialize, Validate, Service, and DB steps are
// skipped; the handler is responsible for body parsing (ctx.BindJSON) and
// setting ctx.Response or calling ctx.Abort.
//
// Must be called before Start() or Handler(). Panics if the server has
// already started or if the method+path conflicts with a registered model route.
//
// An action that would take over a route the framework itself mounts under
// PathPrefix — a probe, a spec document, the global search path, the /files
// endpoints — is refused when the router is built rather than here, because
// which of those exist is not settled until then. Each is reserved only while
// the feature that mounts it is on.
func (c *Server) Action(cfg ActionConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealedLocked() {
		panic("maniflex: Action() must be called before Start() or Handler()")
	}
	// Fail loudly at registration rather than deferring a nil-handler panic to
	// the first real request, where the stack trace is far from this call.
	if cfg.Handler == nil {
		panic("maniflex: ActionConfig.Handler must not be nil")
	}
	if cfg.Method == "" || cfg.Path == "" {
		panic("maniflex: ActionConfig.Method and Path must not be empty")
	}
	c.checkActionConflict(cfg)
	c.actions = append(c.actions, cfg)
	c.oasSteps.actions = append(c.oasSteps.actions, cfg)
}

// AllowPublic declares generated model operations intentionally public for
// ValidateProduction. It does not change runtime behavior: generated routes are
// already passthrough unless Pipeline.Auth middleware protects them.
//
// Call it before Start or Handler — a late call panics. See [Server] for why this panics where Register returns an error.
// Use the same scopes as middleware:
//
//	server.AllowPublic(
//	    maniflex.ForModel("User"),
//	    maniflex.ForOperation(maniflex.OpCreate),
//	)
func (c *Server) AllowPublic(opts ...MiddlewareOption) {
	cfg := MiddlewareConfig{Name: "AllowPublic", Position: Before}
	for _, opt := range opts {
		opt(&cfg)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealedLocked() {
		panic("maniflex: AllowPublic() must be called before Start() or Handler()")
	}
	c.publicAccess = append(c.publicAccess, cfg)
}

// RealtimeDoc configures an AsyncAPI 2.6 document describing the realtime event
// channels clients can subscribe to over the realtime hub (see the realtime
// package). Config.Documentation must also explicitly publish or protect the
// generated documentation endpoints. Declare custom event payloads via
// cfg.Events and/or set cfg.AutoModelEvents to derive
// <model>.created|updated|deleted channels from the registry.
//
// Must be called before Start() or Handler(); a late call panics. See [Server] for why this panics where Register returns an error.
func (c *Server) RealtimeDoc(cfg AsyncAPIConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealedLocked() {
		panic("maniflex: RealtimeDoc() must be called before Start() or Handler()")
	}
	c.asyncCfg = &cfg
}

// GlobalSearchConfig configures the built-in cross-model search endpoint. The
// zero value is valid — every field falls back to a default.
type GlobalSearchConfig struct {
	// Path is the route mounted under PathPrefix. Defaults to "/search".
	Path string
	// DefaultLimit is the merged-result cap when the request omits ?limit=.
	// Defaults to 20.
	DefaultLimit int
	// MaxLimit clamps ?limit= so a client cannot request an unbounded scan.
	// Defaults to 100; set negative to disable the clamp.
	MaxLimit int
	// AllowPublic explicitly declares the search endpoint intentionally public.
	// ValidateProduction otherwise requires a matching Pipeline.Auth policy or
	// Config.HTTPAccessControlled.
	AllowPublic bool
}

// EnableGlobalSearch mounts the built-in cross-model search endpoint at
// {PathPrefix}{Path} (default GET /search). It fans the native full-text search
// out over every model with ModelConfig.GlobalSearchable set and merges the hits
// into one relevance-ranked {"data": [{model, id, snippet, score}, ...]} list.
//
// The endpoint runs only the global Auth pipeline step (and Response) — it does
// NOT apply per-model auth/tenancy middleware — so only opt models into
// GlobalSearchable that are safe to search this way, and gate the endpoint with
// Pipeline.Auth middleware (globally or ForOperation(OpSearch)). For a scoped
// search with the app's own authorisation, build a custom Action that calls
// ctx.Search with an explicit model list instead.
//
// Must be called before Start() or Handler(); a late call panics. See [Server] for why this panics where Register returns an error.
// Apps that never call it gain no new endpoint.
func (c *Server) EnableGlobalSearch(cfg ...GlobalSearchConfig) {
	resolved := GlobalSearchConfig{}
	if len(cfg) > 0 {
		resolved = cfg[0]
	}
	if resolved.Path == "" {
		resolved.Path = "/search"
	}
	if !strings.HasPrefix(resolved.Path, "/") {
		resolved.Path = "/" + resolved.Path
	}
	if resolved.DefaultLimit <= 0 {
		resolved.DefaultLimit = defaultSearchLimit
	}
	if resolved.MaxLimit == 0 {
		resolved.MaxLimit = 100
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealedLocked() {
		panic("maniflex: EnableGlobalSearch() must be called before Start() or Handler()")
	}
	c.globalSearch = &resolved
	c.oasSteps.globalSearch = &resolved
}

// routeShape is one auto-generated route: a human-readable kind (for the panic
// message), the URL split into segments (a path parameter is kept as "{name}"),
// and the HTTP methods mounted on it.
type routeShape struct {
	kind     string
	segments []string
	methods  []string
}

// modelRouteShapes returns the routes mountModel actually mounts for meta, so the
// conflict check sees the same surface the router does. The old check knew only
// the five CRUD routes, so an action shadowing /{model}/export, /{model}/aggregate,
// an attachment path, or a singleton's PATCH sailed past it — and because each
// model is mounted under its own sub-tree, the collision does not panic when the
// router builds: it silently shadows, and the model's endpoint quietly stops
// answering with no error anywhere (DX-7).
//
// Attachment routes are reserved whenever the model declares file fields, even
// though they mount only once storage is configured: SetStorage may run after
// Action(), so the path is claimed defensively rather than raced.
func modelRouteShapes(meta *ModelMeta) []routeShape {
	base := strings.TrimPrefix(meta.TableName, TABLE_NAME_PREFIX)

	if meta.Config.Singleton {
		// One row on the bare path: GET/PATCH, no id subtree, no POST/DELETE/list.
		return []routeShape{{"singleton", []string{base}, []string{"GET", "PATCH", "HEAD", "OPTIONS"}}}
	}

	shapes := []routeShape{
		{"collection", []string{base}, []string{"GET", "POST", "HEAD", "OPTIONS"}},
		{"item", []string{base, "{id}"}, []string{"GET", "PATCH", "DELETE", "HEAD", "OPTIONS"}},
	}
	if meta.Config.ExportEnabled {
		shapes = append(shapes, routeShape{"export", []string{base, "export"}, []string{"GET"}})
	}
	if meta.Config.AggregateEnabled {
		shapes = append(shapes, routeShape{"aggregate", []string{base, "aggregate"}, []string{"GET"}})
	}
	for _, ff := range meta.FileFields() {
		shapes = append(shapes, routeShape{"attachment", []string{base, "{id}", ff.Tags.JSONName}, []string{"GET"}})
		if ff.Tags.PresignedUpload {
			shapes = append(shapes, routeShape{
				"presigned upload",
				[]string{base, ff.Tags.JSONName, "upload-url"},
				[]string{"POST"},
			})
		}
	}
	return shapes
}

// pathSegments splits a URL path into its non-empty segments, so "/users/{id}/"
// and "/users/{id}" both yield [users {id}].
func pathSegments(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// segIsWildcard reports whether a path segment is a chi parameter ("{id}") or the
// catch-all ("*") rather than a literal.
func segIsWildcard(s string) bool {
	return s == "*" || (strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}"))
}

// actionShadowsRoute reports whether an action at (method, segs) would resolve the
// same requests as the model route `shape` and so silently shadow it. That needs
// the same path structure — identical length, literals equal, and a parameter
// aligned with a parameter (its name is irrelevant: the router keys on position,
// not name) — AND a shared method. A parameter opposite a literal addresses a
// different route; so do the model's other methods, since each model is mounted
// under its own sub-tree and the router dispatches the untaken methods there. Both
// facts were verified against the router's actual request routing, not assumed.
func actionShadowsRoute(method string, segs []string, shape routeShape) bool {
	if len(segs) != len(shape.segments) {
		return false
	}
	for i := range segs {
		a, m := segs[i], shape.segments[i]
		if segIsWildcard(a) != segIsWildcard(m) {
			return false // a parameter and a literal address different routes
		}
		if !segIsWildcard(a) && a != m {
			return false // divergent literal — a different branch entirely
		}
	}
	return slices.Contains(shape.methods, method)
}

// checkActionConflict panics if cfg.Method+cfg.Path collides with another action
// or would shadow any route an auto-generated model mounts.
func (c *Server) checkActionConflict(cfg ActionConfig) {
	method := strings.ToUpper(cfg.Method)
	segs := pathSegments(cfg.Path)

	// Reject a second action with the same method+path. chi would mount both and
	// silently serve only the first, so surface it at registration instead.
	norm := strings.TrimSuffix(cfg.Path, "/")
	for _, existing := range c.actions {
		if strings.ToUpper(existing.Method) == method && strings.TrimSuffix(existing.Path, "/") == norm {
			panic(fmt.Sprintf("maniflex: duplicate action %s %s", method, cfg.Path))
		}
	}

	for _, meta := range c.registry.All() {
		// Headless models mount no REST routes, so they can't collide with an
		// action — that is the whole point of registering one behind an action.
		if meta.Config.Headless {
			continue
		}
		for _, shape := range modelRouteShapes(meta) {
			if actionShadowsRoute(method, segs, shape) {
				panic(fmt.Sprintf(
					"maniflex: action %s %s would shadow the auto-generated %s route for model %q",
					method, cfg.Path, shape.kind, meta.Name))
			}
		}
	}
}

// ── Register argument normalisation ──────────────────────────────────────────

// flattenArgs unwraps any combination of struct values, pointers,
// slices-of-any, and ModelConfig values into two parallel slices.
//
// Pairing rule: each ModelConfig is attached to the model that immediately
// precedes it in the argument list. The previous implementation zipped configs
// and models by their respective discovery indices, so a caller writing
// Register(User{}, Post{}, ModelConfig{B}) silently applied B to User (the
// first config matched the first model) instead of Post.
//
// flattenArgs rejects two argument shapes that indicate the caller
// misunderstood the pairing rule:
//   - a ModelConfig at position 0 (no preceding model to attach to)
//   - two ModelConfigs in a row (the second one has no fresh model to bind to)
//
// Both used to be warnings, and the offending config was dropped — so a
// ModelConfig{Headless: true} silently did not apply and the model mounted the
// routes its author thought were suppressed. There is no valid reason to write
// either shape, so both are now registration errors (roadmap 10.1), the same
// answer an unknown mfx: option already gets.
func flattenArgs(args []any) (models []any, configs []ModelConfig, err error) {
	prevWasConfig := false

	// add handles a single, already-unsliced argument: it binds a ModelConfig to
	// the preceding model, or records a struct / pointer-to-struct as a model.
	// Calling it for both top-level args and slice elements applies the
	// "ModelConfig follows its model" rule at any nesting depth — so the
	// idiomatic MustRegister(domainA.Models(), domainB.Models()) pattern, where
	// each Models() slice carries its own inline ModelConfigs, pairs them
	// correctly instead of routing a config struct into ScanModel (which panicked
	// with "model must embed BaseModel").
	add := func(arg any, pos int) {
		if arg == nil {
			return
		}

		// ModelConfig — bind to the previously added model.
		if cfg, ok := arg.(ModelConfig); ok {
			switch {
			case len(models) == 0:
				err = errors.Join(err, fmt.Errorf(
					"ModelConfig at argument position %d has no model to attach to — "+
						"a ModelConfig must follow the model it configures", pos))
			case prevWasConfig:
				err = errors.Join(err, fmt.Errorf(
					"ModelConfig at argument position %d follows another ModelConfig — "+
						"only one ModelConfig per model is honoured, so this one would be dropped", pos))
			default:
				configs[len(models)-1] = cfg
			}
			prevWasConfig = true
			return
		}

		prevWasConfig = false

		// Struct or pointer-to-struct → a model.
		base := reflect.TypeOf(arg)
		for base.Kind() == reflect.Pointer {
			base = base.Elem()
		}
		if base.Kind() == reflect.Struct {
			models = append(models, arg)
			configs = append(configs, ModelConfig{})
		}
	}

	for i, arg := range args {
		if arg == nil {
			continue
		}
		// Slice — flatten one level, handling each element as though it had been
		// passed as a top-level variadic arg, so inline ModelConfigs still bind
		// to the model element that precedes them.
		if v := reflect.ValueOf(arg); v.Kind() == reflect.Slice {
			for j := 0; j < v.Len(); j++ {
				add(v.Index(j).Interface(), i)
			}
			continue
		}
		add(arg, i)
	}
	return
}
