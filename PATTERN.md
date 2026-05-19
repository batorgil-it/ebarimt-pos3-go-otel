# OpenTelemetry Plugin Pattern

A blueprint for implementing an OpenTelemetry tracing plugin on top of any Go SDK
that uses the GORM-style callback pipeline pattern.

Derived directly from the `qpay-go/opentelemetry/tracing` implementation.

---

## Table of Contents

1. [Prerequisites — What the SDK Must Provide](#prerequisites)
2. [Architecture](#architecture)
3. [Span Hierarchy](#span-hierarchy)
4. [Step-by-Step Implementation](#step-by-step-implementation)
   - [1. Module Setup](#1-module-setup)
   - [2. Constants and Options](#2-constants-and-options)
   - [3. Plugin Struct](#3-plugin-struct)
   - [4. Operation Hooks](#4-operation-hooks)
   - [5. Transport Hook (nested processor)](#5-transport-hook-nested-processor)
   - [6. Auth Hooks (optional)](#6-auth-hooks-optional)
5. [The Shared-Context Collision Problem](#the-shared-context-collision-problem)
6. [Context Propagation Chain](#context-propagation-chain)
7. [SDK Requirements Checklist](#sdk-requirements-checklist)
8. [Complete Minimal Template](#complete-minimal-template)

---

## Prerequisites

The SDK must implement the callback pipeline pattern described in `plugin.md`.
Specifically, for this OTel plugin to work, the SDK must provide:

| Requirement | Why it's needed |
|-------------|-----------------|
| `Plugin` interface (`Name() string`, `Initialize(Hooks) error`) | Allows the OTel plugin to register itself |
| `Hooks.Callback() *Callbacks` | Gives the plugin access to every processor |
| `Processor.Before(name)` / `After(name)` | The Before/After anchor points for span start/end |
| `Context.Statement.Context context.Context` | Carries the parent trace context into the hook chain |
| `Context.Statement.Settings sync.Map` | Per-request key/value store for passing the span between Before and After |
| `Context.Statement.Operation string` | Used as the span name |
| `Context.Statement.API.Method string` | Used as the `http.method` attribute |
| `Context.Statement.API.Url + URLExt string` | Used as the `url.path` attribute |
| `Context.Error error` | Checked in the After hook to set span status |
| `Context.AddError(err)` | How the After hook records an error |

---

## Architecture

```
Plugin.Initialize(hooks)
  │
  ├── For every operation processor (create_invoice, get_payment, auth, ...):
  │     register Before → start span, store in Settings, update Context
  │     register After  → load span from Settings, set status, end span
  │
  └── For the shared http_request processor (nested inside every operation):
        register Before → start CHILD span using a DIFFERENT Settings key, update Context
        register After  → load span using that different key, set status, end span
```

The two levels use **different** `Settings` keys to avoid collision:

| Level | Settings key | Span name |
|-------|-------------|-----------|
| Operation | `"otel:span"` | `ctx.Statement.Operation` (e.g. `"create_invoice"`) |
| HTTP transport | `"otel:http:span"` | `"http_request"` (fixed) |

---

## Span Hierarchy

When a token refresh is needed:

```
[caller's active span]                   ← from WithContext(ctx)
  └── create_invoice                     ← operation span
        └── http_request                 ← transport span
              └── auth  OR refresh_auth  ← auth span
```

When the token is cached (common case):

```
[caller's active span]
  └── create_invoice
        └── http_request
```

---

## Step-by-Step Implementation

### 1. Module Setup

Create a separate Go module for the plugin. It depends on the SDK and OTel:

```
mylib/
  go.mod   ← module mylib/opentelemetry
  tracing/
    plugin.go
```

```go
// go.mod
module mylib/opentelemetry

require (
    mylib v1.x.x
    go.opentelemetry.io/otel v1.43.0
    go.opentelemetry.io/otel/trace v1.43.0
)

// During local development, point to the local SDK:
replace mylib => ../mylib
```

Keeping it as a separate module means consumers who don't need tracing don't
pull in OTel dependencies.

---

### 2. Constants and Options

```go
const (
    instrumentationName = "mylib/opentelemetry/tracing"

    // Two different keys because operation and http_request processors
    // share the same *Context — using one key would cause the nested
    // processor to overwrite the outer span reference.
    spanKey     = "otel:span"      // operation-level span
    httpSpanKey = "otel:http:span" // transport-level span (child of operation)
)

type Option func(*config)
type config struct {
    tracerProvider trace.TracerProvider
}

// WithTracerProvider overrides the global TracerProvider.
// Defaults to otel.GetTracerProvider() when not set.
func WithTracerProvider(tp trace.TracerProvider) Option {
    return func(c *config) { c.tracerProvider = tp }
}

func newTracer(opts []Option) trace.Tracer {
    cfg := &config{}
    for _, opt := range opts {
        opt(cfg)
    }
    tp := cfg.tracerProvider
    if tp == nil {
        tp = otel.GetTracerProvider()
    }
    return tp.Tracer(instrumentationName)
}
```

---

### 3. Plugin Struct

```go
type TracingPlugin struct {
    tracer trace.Tracer
}

func NewPlugin(opts ...Option) *TracingPlugin {
    return &TracingPlugin{tracer: newTracer(opts)}
}

// Name must be unique across all registered plugins.
func (p *TracingPlugin) Name() string { return "otel:tracing" }

// Initialize registers all hooks.
func (p *TracingPlugin) Initialize(h mylib.Hooks) error {
    cb := h.Callback()

    // Step A: register operation-level hooks for every named operation
    type entry struct {
        proc *mylib.Processor
        name string // the default callback name to anchor Before/After against
    }
    ops := []entry{
        {cb.Auth(),          "mylib:auth"},
        {cb.RefreshAuth(),   "mylib:refresh_auth"},
        {cb.CreateItem(),    "mylib:create_item"},
        {cb.GetItem(),       "mylib:get_item"},
        // ... all other operations ...
    }
    for _, op := range ops {
        if err := registerOperationHooks(p.tracer, op.proc, op.name); err != nil {
            return err
        }
    }

    // Step B: register transport-level hooks on the shared http_request processor.
    // This is wired separately because it is a NESTED processor — it runs
    // inside each operation's default callback, sharing the same *Context.
    return registerHttpHooks(p.tracer, cb.HttpRequest())
}
```

---

### 4. Operation Hooks

```go
func registerOperationHooks(tracer trace.Tracer, proc *mylib.Processor, defaultName string) error {
    // BEFORE: start a span and store it plus the updated context.
    if err := proc.Before(defaultName).Register(
        "otel:"+defaultName+":before",
        func(ctx *mylib.Context) {
            newCtx, span := tracer.Start(
                ctx.Statement.Context,      // parent: from WithContext() or Background
                ctx.Statement.Operation,    // span name = operation name
                trace.WithSpanKind(trace.SpanKindClient),
                trace.WithAttributes(
                    attribute.String("rpc.service", "mylib"),
                    attribute.String("http.method", ctx.Statement.API.Method),
                    attribute.String("url.path", ctx.Statement.API.Url+ctx.Statement.URLExt),
                ),
            )
            ctx.Statement.Settings.Store(spanKey, span)
            // !! Must update Context so nested processors (http_request, auth)
            // create their spans as children of this one.
            ctx.Statement.Context = newCtx
        },
    ); err != nil {
        return err
    }

    // AFTER: end the span, recording any error.
    return proc.After(defaultName).Register(
        "otel:"+defaultName+":after",
        func(ctx *mylib.Context) {
            v, ok := ctx.Statement.Settings.Load(spanKey)
            if !ok {
                return
            }
            span := v.(trace.Span)
            if ctx.Error != nil {
                span.RecordError(ctx.Error)
                span.SetStatus(codes.Error, ctx.Error.Error())
            } else {
                span.SetStatus(codes.Ok, "")
            }
            span.End()
        },
    )
}
```

**Key rules for the operation Before hook:**
- Use `ctx.Statement.Context` as the parent (not `context.Background()`). This is how the caller's trace propagates in.
- Store the span under `spanKey`.
- **Update `ctx.Statement.Context = newCtx`** — this is the most common mistake to miss. Without it, nested spans (http_request, auth) will be siblings instead of children.

---

### 5. Transport Hook (nested processor)

The `http_request` processor runs **inside** the operation's default callback,
sharing the same `*Context`. It must:

- Use a **different Settings key** (`httpSpanKey`) — the operation Before hook
  already stored a span under `spanKey`; overwriting it would cause the operation
  After hook to end the wrong span.
- Use a **fixed span name** (`"http_request"`) — `ctx.Statement.Operation` still
  holds the outer operation name (e.g. `"create_invoice"`), which would produce
  a confusingly duplicate name.
- **Update `ctx.Statement.Context = newCtx`** so auth spans (which fire inside
  `http_request`) become children of it.

```go
func registerHttpHooks(tracer trace.Tracer, proc *mylib.Processor) error {
    if err := proc.Before("mylib:http_request").Register(
        "otel:http_request:before",
        func(ctx *mylib.Context) {
            // ctx.Statement.Context now holds the operation span as active parent.
            newCtx, span := tracer.Start(
                ctx.Statement.Context,
                "http_request",             // fixed name — NOT ctx.Statement.Operation
                trace.WithSpanKind(trace.SpanKindClient),
                trace.WithAttributes(
                    attribute.String("rpc.service", "mylib"),
                    attribute.String("http.method", ctx.Statement.API.Method),
                    attribute.String("url.path", ctx.Statement.API.Url+ctx.Statement.URLExt),
                ),
            )
            ctx.Statement.Settings.Store(httpSpanKey, span) // different key!
            ctx.Statement.Context = newCtx // propagate for auth child spans
        },
    ); err != nil {
        return err
    }

    return proc.After("mylib:http_request").Register(
        "otel:http_request:after",
        func(ctx *mylib.Context) {
            v, ok := ctx.Statement.Settings.Load(httpSpanKey) // different key!
            if !ok {
                return
            }
            span := v.(trace.Span)
            if ctx.Error != nil {
                span.RecordError(ctx.Error)
                span.SetStatus(codes.Error, ctx.Error.Error())
            } else {
                span.SetStatus(codes.Ok, "")
            }
            span.End()
        },
    )
}
```

---

### 6. Auth Hooks (optional)

Auth (`auth`, `refresh_auth`) is handled by the **same** `registerOperationHooks`
function as every other operation. No special treatment is needed in the plugin.

What makes auth spans appear as children is the SDK-side responsibility:
the SDK's `httpRequestQPay` (or equivalent transport function) must accept
and forward the `context.Context` from the operation's `*Context` all the way
into `execAuth` / `execRefreshAuth`. The plugin side is identical.

```
// SDK side (not the plugin) — what must be true:
func (q *client) httpRequest(goCtx context.Context, ...) error {
    _, err := q.auth(goCtx)  // ← goCtx forwarded here
    ...
}
func (q *client) execAuth(goCtx context.Context) (TokenResponse, error) {
    ctx := q.newContext(goCtx, "auth", ...)  // ← goCtx used as parent
    q.cbs.Auth().Execute(ctx)
    ...
}
```

If the SDK uses `context.Background()` instead of forwarding `goCtx`, auth spans
will appear as disconnected root spans rather than children.

---

## The Shared-Context Collision Problem

This is the most important design issue when writing plugins for nested processors.

**Problem:** When `http_request` fires inside an operation, it reuses the same
`*Context`. If both levels store their span under the same key:

```
op Before    → Settings["otel:span"] = op_span
  http Before → Settings["otel:span"] = http_span  ← OVERWRITES op_span!
  http After  → loads "otel:span" = http_span → ends it ✓
op After     → loads "otel:span" = http_span (already ended!) → op_span LOST
```

Result: `op_span` is never ended → never exported to your tracing backend.
You'd see only `http_span` in traces, but it would carry the operation's name
(since both use `ctx.Statement.Operation`), making it look like the operation
span when it's actually the transport span.

**Solution:** Use distinct keys per level:

```
op Before    → Settings["otel:span"] = op_span
  http Before → Settings["otel:http:span"] = http_span   ← different key
  http After  → loads "otel:http:span" → ends http_span ✓
op After     → loads "otel:span" → ends op_span ✓
```

**Rule:** Any processor that is called from within another processor's default
callback (nested execution) MUST use a different `Settings` key if it also
wants to store a span reference.

---

## Context Propagation Chain

Every Before hook that starts a span must update `ctx.Statement.Context`:

```
WithContext(userCtx)                     ← user sets root context
  └── op Before: newCtx, span = Start(userCtx, "create_item")
                 ctx.Statement.Context = newCtx     ← update!
        └── http Before: newCtx2, span = Start(newCtx, "http_request")
                         ctx.Statement.Context = newCtx2  ← update!
              └── auth Before: newCtx3, span = Start(newCtx2, "auth")
                               ctx.Statement.Context = newCtx3
```

If you skip updating `ctx.Statement.Context` in any Before hook, all
subsequent nested spans lose the parent link and become root spans.

---

## SDK Requirements Checklist

Before writing the OTel plugin, verify the SDK satisfies all of these:

- [ ] `Statement.Context context.Context` — initialized and threaded through
- [ ] SDK's transport function accepts `context.Context` parameter
- [ ] SDK's auth function accepts `context.Context` parameter  
- [ ] Auth's `execAuth` / `execRefreshAuth` use the passed `context.Context`
      (not `context.Background()`) when building the auth `*Context`
- [ ] `Statement.Settings sync.Map` — safe for concurrent use
- [ ] `Statement.Operation string` — set before processor executes
- [ ] `Statement.API.Method` and `Statement.API.Url` — set before processor executes
- [ ] `Context.Error` — set by `AddError`, checked in After hooks
- [ ] A shared `http_request` processor that all operation default callbacks route through
- [ ] `WithContext(ctx) Interface` — returns a session that sets `Statement.Context`

---

## Complete Minimal Template

```go
package tracing

import (
    "mylib"
    "go.opentelemetry.io/otel"
    "go.opentelemetry.io/otel/attribute"
    "go.opentelemetry.io/otel/codes"
    "go.opentelemetry.io/otel/trace"
)

const (
    instrumentationName = "mylib/opentelemetry/tracing"
    spanKey             = "otel:span"
    httpSpanKey         = "otel:http:span"
)

type Option func(*config)
type config struct{ tracerProvider trace.TracerProvider }

func WithTracerProvider(tp trace.TracerProvider) Option {
    return func(c *config) { c.tracerProvider = tp }
}

func newTracer(opts []Option) trace.Tracer {
    cfg := &config{}
    for _, o := range opts { o(cfg) }
    tp := cfg.tracerProvider
    if tp == nil { tp = otel.GetTracerProvider() }
    return tp.Tracer(instrumentationName)
}

type Plugin struct{ tracer trace.Tracer }

func NewPlugin(opts ...Option) *Plugin { return &Plugin{tracer: newTracer(opts)} }
func (p *Plugin) Name() string        { return "otel:tracing" }

func (p *Plugin) Initialize(h mylib.Hooks) error {
    cb := h.Callback()
    for _, op := range []struct {
        proc *mylib.Processor
        name string
    }{
        {cb.Auth(),        "mylib:auth"},
        {cb.RefreshAuth(), "mylib:refresh_auth"},
        {cb.CreateItem(),  "mylib:create_item"},
        // ... add all operations ...
    } {
        if err := registerHooks(p.tracer, op.proc, op.name); err != nil {
            return err
        }
    }
    return registerHttpHooks(p.tracer, cb.HttpRequest())
}

func registerHooks(tracer trace.Tracer, proc *mylib.Processor, defaultName string) error {
    if err := proc.Before(defaultName).Register(
        "otel:"+defaultName+":before",
        func(ctx *mylib.Context) {
            newCtx, span := tracer.Start(ctx.Statement.Context, ctx.Statement.Operation,
                trace.WithSpanKind(trace.SpanKindClient),
                trace.WithAttributes(
                    attribute.String("rpc.service", "mylib"),
                    attribute.String("http.method", ctx.Statement.API.Method),
                    attribute.String("url.path", ctx.Statement.API.Url+ctx.Statement.URLExt),
                ),
            )
            ctx.Statement.Settings.Store(spanKey, span)
            ctx.Statement.Context = newCtx // propagate!
        },
    ); err != nil {
        return err
    }
    return proc.After(defaultName).Register(
        "otel:"+defaultName+":after",
        func(ctx *mylib.Context) {
            v, ok := ctx.Statement.Settings.Load(spanKey)
            if !ok { return }
            span := v.(trace.Span)
            if ctx.Error != nil {
                span.RecordError(ctx.Error)
                span.SetStatus(codes.Error, ctx.Error.Error())
            } else {
                span.SetStatus(codes.Ok, "")
            }
            span.End()
        },
    )
}

func registerHttpHooks(tracer trace.Tracer, proc *mylib.Processor) error {
    if err := proc.Before("mylib:http_request").Register(
        "otel:http_request:before",
        func(ctx *mylib.Context) {
            newCtx, span := tracer.Start(ctx.Statement.Context, "http_request",
                trace.WithSpanKind(trace.SpanKindClient),
                trace.WithAttributes(
                    attribute.String("rpc.service", "mylib"),
                    attribute.String("http.method", ctx.Statement.API.Method),
                    attribute.String("url.path", ctx.Statement.API.Url+ctx.Statement.URLExt),
                ),
            )
            ctx.Statement.Settings.Store(httpSpanKey, span) // different key!
            ctx.Statement.Context = newCtx
        },
    ); err != nil {
        return err
    }
    return proc.After("mylib:http_request").Register(
        "otel:http_request:after",
        func(ctx *mylib.Context) {
            v, ok := ctx.Statement.Settings.Load(httpSpanKey) // different key!
            if !ok { return }
            span := v.(trace.Span)
            if ctx.Error != nil {
                span.RecordError(ctx.Error)
                span.SetStatus(codes.Error, ctx.Error.Error())
            } else {
                span.SetStatus(codes.Ok, "")
            }
            span.End()
        },
    )
}
```
