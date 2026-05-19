// Package tracing is an OpenTelemetry tracing plugin for the
// ebarimt-pos3-go SDK.
//
// It follows the GORM-style plugin pattern: every SDK operation gets an
// operation-level span, and every underlying HTTP call gets a child span.
//
// # Usage
//
//	import (
//	    ebarimt "github.com/batorgil-it/ebarimt-pos3-go"
//	    "github.com/batorgil-it/ebarimt-pos3-go-otel/tracing"
//	)
//
//	client, _ := ebarimt.New(ebarimt.Input{
//	    Endpoint:    "http://pos:7080",
//	    MerchantTin: "37900846788",
//	    PosNo:       "101317341",
//	    Plugins:     []ebarimt.Plugin{tracing.NewPlugin()},
//	})
//
//	// Attach a request-scoped parent span via WithContext:
//	ctx, span := tracer.Start(req.Context(), "checkout")
//	defer span.End()
//	result, err := client.WithContext(ctx).Create(input)
//
// # Span hierarchy
//
//	[caller's active span]         ← from WithContext(ctx)
//	  └── create                   ← operation span
//	        └── receipt_send       ← nested operation span
//	              └── http_request ← transport span (pos3:http_pos_request)
//
// # Shared-context collision
//
// Operation and HTTP transport processors share the same *EbarimtClient.
// To prevent the HTTP Before hook from overwriting the operation span stored
// in Settings, two distinct keys are used:
//
//	spanKey     = "otel:span"       — operation level
//	httpSpanKey = "otel:http:span"  — HTTP transport level
package tracing

import (
	"net/http"

	ebarimt "github.com/batorgil-it/ebarimt-pos3-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	instrumentationName = "github.com/batorgil-it/ebarimt-pos3-go-otel/tracing"

	// spanKey stores the operation-level span between a processor's Before
	// and After hooks.
	spanKey = "otel:span"

	// httpSpanKey stores the HTTP transport span — a child of the operation
	// span.  A different key is required because the httpPosRequest /
	// httpRequest processors share the same *EbarimtClient as their parent
	// operation; using spanKey would overwrite the operation span reference.
	httpSpanKey = "otel:http:span"
)

// ── Options ───────────────────────────────────────────────────────────────────

// Option configures the tracing plugin.
type Option func(*config)

type config struct {
	tracerProvider trace.TracerProvider
}

// WithTracerProvider overrides the TracerProvider used to create spans.
// When not set, otel.GetTracerProvider() (the global provider) is used.
func WithTracerProvider(tp trace.TracerProvider) Option {
	return func(c *config) { c.tracerProvider = tp }
}

func newTracer(opts []Option) trace.Tracer {
	cfg := &config{}
	for _, o := range opts {
		o(cfg)
	}
	tp := cfg.tracerProvider
	if tp == nil {
		tp = otel.GetTracerProvider()
	}
	return tp.Tracer(instrumentationName)
}

// ── Plugin ────────────────────────────────────────────────────────────────────

// Plugin is an OpenTelemetry tracing plugin for the ebarimt-pos3-go SDK.
type Plugin struct {
	tracer trace.Tracer
}

// NewPlugin creates a new tracing plugin with optional configuration.
func NewPlugin(opts ...Option) *Plugin {
	return &Plugin{tracer: newTracer(opts)}
}

// Name returns the unique plugin identifier.
func (p *Plugin) Name() string { return "otel:tracing" }

// Initialize registers Before/After hooks on every operation and HTTP processor.
// It follows the pattern described in PATTERN.md:
//
//   - Operation processors get a span keyed by spanKey.
//   - HTTP transport processors (httpPosRequest / httpRequest) get a child span
//     keyed by httpSpanKey to avoid colliding with the outer operation span.
//   - Auth is treated as a regular operation (same registerOperationHooks call).
func (p *Plugin) Initialize(e *ebarimt.EbarimtClient) error {
	cb := e.Callback()

	// ── Operation-level hooks ─────────────────────────────────────────────────
	//
	// Each entry pairs a Processor with the name of its default callback.
	// The Before hook fires BEFORE the default callback; the After hook fires
	// AFTER it (including after any nested httpPosRequest / httpRequest calls).
	type entry struct {
		proc *ebarimt.Processor
		name string // default callback anchor name
	}

	ops := []entry{
		// POS operations
		{cb.Create(),        "ebarimt:build_request"},
		{cb.ReceiptSend(),   "ebarimt:receipt_send"},
		{cb.ReceiptDelete(), "ebarimt:receipt_delete"},
		{cb.SendData(),      "ebarimt:send_data"},
		{cb.Info(),          "ebarimt:info"},
		{cb.BankAccounts(),  "ebarimt:bank_accounts"},

		// Цахим төлбөрийн баримт / Public API
		{cb.GetInfo(),           "ebarimt:get_info"},
		{cb.GetTinInfo(),        "ebarimt:get_tin_info"},
		{cb.GetBranchInfo(),     "ebarimt:get_branch_info"},
		{cb.GetSalesTotalData(), "ebarimt:get_sales_total_data"},
		{cb.GetSalesListERP(),   "ebarimt:get_sales_list_erp"},
		{cb.SaveOprMerchants(),  "ebarimt:save_opr_merchants"},

		// Хялбар бүртгэл / Easy Register
		{cb.ConsumerInfo(),           "ebarimt:consumer_info"},
		{cb.GetProfile(),             "ebarimt:get_profile"},
		{cb.ApproveQr(),              "ebarimt:approve_qr"},
		{cb.ForiegnerPassportInfo(),  "ebarimt:foreigner_passport_info"},
		{cb.ForiegnerCustomerNoInfo(), "ebarimt:foreigner_customer_no_info"},
		{cb.ForiegnerInfoRegister(),  "ebarimt:foreigner_info_register"},

		// Auth — treated identically to other operations.
		// Its span becomes a child of the HTTP transport span when
		// pos3 forwards the context into execAuth (SDK responsibility).
		{cb.Auth(), "pos3:auth"},
	}

	for _, op := range ops {
		if err := registerOperationHooks(p.tracer, op.proc, op.name); err != nil {
			return err
		}
	}

	// ── HTTP transport hooks ──────────────────────────────────────────────────
	//
	// httpPosRequest fires inside POS operation default callbacks.
	// httpRequest fires inside public-API operation default callbacks.
	// Both share the same *EbarimtClient as their parent operation, so they
	// must use httpSpanKey (not spanKey) to avoid overwriting the outer span.

	if err := registerHTTPHooks(p.tracer, cb.HTTPPosRequest(), "pos3:http_pos_request"); err != nil {
		return err
	}
	return registerHTTPHooks(p.tracer, cb.HTTPRequest(), "pos3:http_request")
}

// ── registerOperationHooks ────────────────────────────────────────────────────

// registerOperationHooks attaches a Before and After hook pair to proc.
//
//   - Before(defaultName): starts a client span using Statement.Operation as
//     the name, stores it under spanKey, and updates Statement.Context so that
//     nested processors (httpPosRequest, httpRequest) create their spans as
//     children of this one.
//
//   - After(defaultName): loads the span, records any error, and ends it.
func registerOperationHooks(tracer trace.Tracer, proc *ebarimt.Processor, defaultName string) error {
	if err := proc.Before(defaultName).Register(
		"otel:"+defaultName+":before",
		func(e *ebarimt.EbarimtClient) {
			newCtx, span := tracer.Start(
				e.Statement.Context,
				e.Statement.Operation,
				trace.WithSpanKind(trace.SpanKindClient),
				trace.WithAttributes(
					attribute.String("rpc.system", "ebarimt"),
					attribute.String("rpc.service", "ebarimt-pos3"),
					attribute.String("rpc.method", e.Statement.Operation),
				),
			)
			e.Statement.Settings.Store(spanKey, span)
			// Critical: update Context so nested HTTP/auth spans become children.
			e.Statement.Context = newCtx
		},
	); err != nil {
		return err
	}

	return proc.After(defaultName).Register(
		"otel:"+defaultName+":after",
		func(e *ebarimt.EbarimtClient) {
			v, ok := e.Statement.Settings.Load(spanKey)
			if !ok {
				return
			}
			span := v.(trace.Span)
			if e.Error != nil {
				span.RecordError(e.Error)
				span.SetStatus(codes.Error, e.Error.Error())
			} else {
				span.SetStatus(codes.Ok, "")
			}
			span.End()
			e.Statement.Settings.Delete(spanKey)
		},
	)
}

// ── registerHTTPHooks ─────────────────────────────────────────────────────────

// registerHTTPHooks attaches a Before and After hook pair to the HTTP
// transport processor (httpPosRequest or httpRequest).
//
// Key differences from registerOperationHooks:
//
//  1. Uses httpSpanKey (not spanKey) — avoids overwriting the outer operation
//     span which is stored in Settings under spanKey on the same *EbarimtClient.
//  2. Uses a fixed span name derived from the processor default callback name
//     rather than Statement.Operation (which still holds the outer operation
//     name at this point).
//  3. Adds HTTP-specific attributes from Statement.HTTP (method, URL, status).
func registerHTTPHooks(tracer trace.Tracer, proc *ebarimt.Processor, defaultName string) error {
	if err := proc.Before(defaultName).Register(
		"otel:"+defaultName+":before",
		func(e *ebarimt.EbarimtClient) {
			attrs := []attribute.KeyValue{
				attribute.String("rpc.system", "ebarimt"),
			}
			if h := e.Statement.HTTP; h != nil {
				attrs = append(attrs,
					attribute.String("http.request.method", h.APIDesc.Method),
					attribute.String("url.full", h.APIDesc.Url+h.Ext),
				)
				if h.APIDesc.Method == http.MethodPost {
					attrs = append(attrs, attribute.Int("http.request.body.size", len(h.ReqBody)))
				}
			}

			// Use a fixed, human-readable span name for the transport layer.
			// Statement.Operation still holds the outer operation name here.
			spanName := "http_pos_request"
			if defaultName == "pos3:http_request" {
				spanName = "http_request"
			}

			newCtx, span := tracer.Start(
				e.Statement.Context,
				spanName,
				trace.WithSpanKind(trace.SpanKindClient),
				trace.WithAttributes(attrs...),
			)
			e.Statement.Settings.Store(httpSpanKey, span) // different key!
			// Update Context so any auth spans created inside become children.
			e.Statement.Context = newCtx
		},
	); err != nil {
		return err
	}

	return proc.After(defaultName).Register(
		"otel:"+defaultName+":after",
		func(e *ebarimt.EbarimtClient) {
			v, ok := e.Statement.Settings.Load(httpSpanKey) // different key!
			if !ok {
				return
			}
			span := v.(trace.Span)

			// Attach response attributes now that the HTTP call has completed.
			if h := e.Statement.HTTP; h != nil && h.StatusCode > 0 {
				span.SetAttributes(attribute.Int("http.response.status_code", h.StatusCode))
			}

			if e.Error != nil {
				span.RecordError(e.Error)
				span.SetStatus(codes.Error, e.Error.Error())
			} else {
				span.SetStatus(codes.Ok, "")
			}
			span.End()
			e.Statement.Settings.Delete(httpSpanKey)
		},
	)
}
