//go:build js && wasm

// Command chronicle-wasm is the browser playground's engine: the chronicle
// library compiled to WebAssembly over an in-memory store, exposing a small
// JSON API on the global "chronicle" object. It has no backend — one
// chronicle.Log lives in the visitor's tab and resets on reload.
//
// The transaction clock is a chronicle.FixedClock the page controls through
// setClock, so the demo can place a write at a chosen transaction instant and
// show a retroactive correction as two coexisting beliefs. That is a teaching
// affordance only: in a real deployment transaction time is system-assigned
// and no caller can write it. The library forbids writing TxFrom/TxTo whatever
// clock is injected — an injected clock can slow the transaction axis but never
// rewind it, because every write is ratcheted strictly forward.
//
// This file carries the js && wasm build constraint so the native toolchain —
// go build ./..., go vet ./..., go test ./..., golangci-lint — never tries to
// compile it (syscall/js exists only under GOOS=js). The root module stays
// zero-dependency: syscall/js is stdlib and adds nothing to go.sum.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"syscall/js"
	"time"

	"github.com/zkrebbekx/chronicle"
)

// baseClock is the transaction instant a freshly reset log starts at. Manual
// writes that do not set the clock land here (ratcheted forward per write);
// scenarios set their own instants.
func baseClock() time.Time { return time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC) }

// The JSON keys and error code that more than one response uses.
const (
	keyTxAt    = "txAt"
	keyRecords = "records"
	keyPath    = "path"
	keyClock   = "clock"
	keyCode    = "code"
)

// The errors the handlers return for bad input.
var (
	errBadTime         = errors.New("cannot parse time")
	errUnknownScenario = errors.New("unknown scenario")
)

// engine holds the single in-memory log the whole page shares. WebAssembly is
// single-threaded and JS callbacks are serialized on the event loop, so the
// mutex only guards against a reset landing between a write's own steps.
type engine struct {
	mu    sync.Mutex
	log   *chronicle.Log
	store *chronicle.MemStore
	clock *chronicle.FixedClock
}

// rebuild replaces the log with a fresh, empty one. The caller holds e.mu.
func (e *engine) rebuild() {
	e.clock = chronicle.NewFixedClock(baseClock())
	e.store = chronicle.NewMemStore()
	e.log = chronicle.NewLog(e.store, chronicle.WithClock(e.clock))
}

func main() {
	ctx := context.Background()
	e := &engine{}
	e.mu.Lock()
	e.rebuild()
	e.mu.Unlock()

	obj := map[string]any{}
	reg := func(name string, fn func(context.Context, []byte) (any, error)) { register(ctx, obj, name, fn) }
	reg("setClock", e.handleSetClock)
	reg("put", e.handleWrite(e.put))
	reg("correct", e.handleWrite(e.correct))
	reg("get", e.handleGet)
	reg("timeline", e.handleTimeline)
	reg("history", e.handleHistory)
	reg("fieldHistory", e.handleFieldHistory)
	reg("query", e.handleQuery)
	reg("reset", e.handleReset)
	reg("loadScenario", e.handleLoadScenario)
	obj["scenarios"] = toJS(scenarioList())

	js.Global().Set("chronicle", js.ValueOf(obj))
	js.Global().Set("__chronicleReady", js.ValueOf(true))
	if cb := js.Global().Get("__chronicleOnReady"); cb.Type() == js.TypeFunction {
		cb.Invoke()
	}

	// Keep the Go runtime alive for the lifetime of the page.
	select {}
}

// register wraps a handler so every call recovers from a panic into a returned
// {error} rather than tearing down the wasm instance, and marshals the result
// to a real JS object.
func register(ctx context.Context, obj map[string]any, name string, fn func(context.Context, []byte) (any, error)) {
	obj[name] = js.FuncOf(func(_ js.Value, args []js.Value) (result any) {
		defer func() {
			if r := recover(); r != nil {
				result = toJS(map[string]any{"error": fmt.Sprintf("panic: %v", r), keyCode: "panic"})
			}
		}()
		in := input(args)
		out, err := fn(ctx, in)
		if err != nil {
			return toJS(errObj(err))
		}
		return toJS(out)
	})
}

// input normalises the first argument to JSON bytes. A JS object is
// stringified; a bare string is passed through verbatim (setClock and
// loadScenario accept one); anything absent becomes an empty object.
func input(args []js.Value) []byte {
	if len(args) == 0 {
		return []byte("{}")
	}
	a := args[0]
	switch a.Type() {
	case js.TypeString:
		return []byte(a.String())
	case js.TypeUndefined, js.TypeNull:
		return []byte("{}")
	case js.TypeBoolean, js.TypeNumber, js.TypeSymbol, js.TypeObject, js.TypeFunction:
		return []byte(js.Global().Get("JSON").Call("stringify", a).String())
	default:
		return []byte(js.Global().Get("JSON").Call("stringify", a).String())
	}
}

// toJS marshals a Go value and parses it back into a native JS object so the
// page receives structured data rather than a string to parse itself.
func toJS(v any) js.Value {
	b, err := json.Marshal(v)
	if err != nil {
		return js.ValueOf(map[string]any{"error": err.Error(), keyCode: "marshal"})
	}
	return js.Global().Get("JSON").Call("parse", string(b))
}

// errObj renders an error as the page's error shape, mapping chronicle's
// sentinels loosely onto stable string codes.
func errObj(err error) map[string]any {
	return map[string]any{"error": err.Error(), keyCode: errCode(err)}
}

func errCode(err error) string {
	switch {
	case errors.Is(err, chronicle.ErrNotFound):
		return "not_found"
	case errors.Is(err, chronicle.ErrInvalidInterval):
		return "invalid_interval"
	case errors.Is(err, chronicle.ErrMissingActor):
		return "missing_actor"
	case errors.Is(err, chronicle.ErrUnknownKind):
		return "unknown_kind"
	case errors.Is(err, chronicle.ErrMissingEntityID):
		return "missing_entity"
	case errors.Is(err, chronicle.ErrInvalidPath):
		return "invalid_path"
	case errors.Is(err, chronicle.ErrCodec):
		return "codec"
	case errors.Is(err, chronicle.ErrInvalidMeta), errors.Is(err, chronicle.ErrInvalidField):
		return "invalid_field"
	default:
		return "error"
	}
}

// --- JSON shapes returned to the page ---------------------------------------

type actorJSON struct {
	ID   string `json:"id"`
	Type string `json:"type,omitempty"`
	Name string `json:"name,omitempty"`
}

type recordJSON struct {
	ID        string          `json:"id"`
	Kind      string          `json:"kind"`
	Entity    string          `json:"entity"`
	Data      json.RawMessage `json:"data"`
	ValidFrom string          `json:"validFrom"`
	ValidTo   string          `json:"validTo"`
	TxFrom    string          `json:"txFrom"`
	TxTo      string          `json:"txTo"`
	Current   bool            `json:"current"`
	Actor     actorJSON       `json:"actor"`
	Reason    string          `json:"reason,omitempty"`
	Intent    string          `json:"intent"`
}

func recJSON(r chronicle.Record) recordJSON {
	data := r.Data
	if len(data) == 0 {
		data = json.RawMessage("null")
	}
	return recordJSON{
		ID:        string(r.ID),
		Kind:      r.Kind,
		Entity:    r.EntityID,
		Data:      json.RawMessage(data),
		ValidFrom: fmtTime(r.ValidFrom),
		ValidTo:   fmtTime(r.ValidTo),
		TxFrom:    fmtTime(r.TxFrom),
		TxTo:      fmtTime(r.TxTo),
		Current:   r.IsCurrent(),
		Actor:     actorJSON{ID: r.Actor.ID, Type: r.Actor.Type, Name: r.Actor.Name},
		Reason:    r.Reason,
		Intent:    r.Intent.String(),
	}
}

func recsJSON(rs []chronicle.Record) []recordJSON {
	out := make([]recordJSON, len(rs))
	for i := range rs {
		r := &rs[i]
		out[i] = recJSON(*r)
	}
	return out
}

// fmtTime renders an instant as RFC 3339, or "" for the zero time, which on
// either axis is an unbounded end.
func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// parseTime accepts RFC 3339, a bare date, or "" (the unbounded / zero time).
func parseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("%w %q (want RFC 3339 or YYYY-MM-DD)", errBadTime, s)
}

// --- write handlers ---------------------------------------------------------

type putIn struct {
	Kind      string          `json:"kind"`
	Entity    string          `json:"entity"`
	Data      json.RawMessage `json:"data"`
	ValidFrom string          `json:"validFrom"`
	ValidTo   string          `json:"validTo"`
	Reason    string          `json:"reason"`
	Actor     string          `json:"actor"`
}

// writeFunc is [engine.put] or [engine.correct].
type writeFunc func(ctx context.Context, kind, entity string, data []byte, vf, vt time.Time, actor, reason string) (chronicle.Result, error)

// handleWrite returns the handler that decodes a write and makes it with
// write.
func (e *engine) handleWrite(write writeFunc) func(context.Context, []byte) (any, error) {
	return func(ctx context.Context, in []byte) (any, error) {
		var p putIn
		if err := json.Unmarshal(in, &p); err != nil {
			return nil, err
		}
		vf, err := parseTime(p.ValidFrom)
		if err != nil {
			return nil, fmt.Errorf("validFrom: %w", err)
		}
		vt, err := parseTime(p.ValidTo)
		if err != nil {
			return nil, fmt.Errorf("validTo: %w", err)
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		res, err := write(ctx, p.Kind, p.Entity, dataBytes(p.Data), vf, vt, p.Actor, p.Reason)
		if err != nil {
			return nil, err
		}
		return resultJSON(res), nil
	}
}

// put and correct are the unlocked write paths shared by the exported
// handlers and the scenario scripts. The caller holds e.mu.
func (e *engine) put(ctx context.Context, kind, entity string, data []byte, vf, vt time.Time, actor, reason string) (chronicle.Result, error) {
	return e.log.Put(ctx, kind, entity, data, vf, vt, user(actor), reasonOpts(reason)...)
}

func (e *engine) correct(ctx context.Context, kind, entity string, data []byte, vf, vt time.Time, actor, reason string) (chronicle.Result, error) {
	return e.log.Correct(ctx, kind, entity, data, vf, vt, user(actor), reasonOpts(reason)...)
}

// user is the actor the playground writes as: a user named by the page.
func user(name string) chronicle.Actor {
	return chronicle.Actor{ID: name, Name: name, Type: "user"}
}

func reasonOpts(reason string) []chronicle.WriteOption {
	if reason == "" {
		return nil
	}
	return []chronicle.WriteOption{chronicle.WithReason(reason)}
}

func dataBytes(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return []byte("{}")
	}
	return []byte(raw)
}

func resultJSON(res chronicle.Result) map[string]any {
	superseded := make([]string, len(res.Superseded))
	for i, id := range res.Superseded {
		superseded[i] = string(id)
	}
	return map[string]any{
		keyTxAt:      fmtTime(res.TxAt),
		"record":     recJSON(res.Record),
		"written":    recsJSON(res.Written),
		"superseded": superseded,
	}
}

// --- read handlers ----------------------------------------------------------

type getIn struct {
	Kind    string `json:"kind"`
	Entity  string `json:"entity"`
	ValidAt string `json:"validAt"`
	TxAt    string `json:"txAt"`
}

func (e *engine) handleGet(ctx context.Context, in []byte) (any, error) {
	var g getIn
	if err := json.Unmarshal(in, &g); err != nil {
		return nil, err
	}
	va, err := parseTime(g.ValidAt)
	if err != nil {
		return nil, fmt.Errorf("validAt: %w", err)
	}
	ta, err := parseTime(g.TxAt)
	if err != nil {
		return nil, fmt.Errorf("txAt: %w", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	rec, err := e.log.Get(ctx, g.Kind, g.Entity, chronicle.As{ValidAt: va, TxAt: ta})
	if errors.Is(err, chronicle.ErrNotFound) {
		// Not an error to the page: an empty cell is a fact, not a failure.
		return map[string]any{"found": false}, nil
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"found": true, "record": recJSON(*rec)}, nil
}

func (e *engine) handleTimeline(ctx context.Context, in []byte) (any, error) {
	var g getIn
	if err := json.Unmarshal(in, &g); err != nil {
		return nil, err
	}
	ta, err := parseTime(g.TxAt)
	if err != nil {
		return nil, fmt.Errorf("txAt: %w", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	recs, err := e.log.Timeline(ctx, g.Kind, g.Entity, chronicle.As{TxAt: ta})
	if err != nil {
		return nil, err
	}
	return map[string]any{keyRecords: recsJSON(recs)}, nil
}

func (e *engine) handleHistory(ctx context.Context, in []byte) (any, error) {
	var g getIn
	if err := json.Unmarshal(in, &g); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	recs, err := e.log.History(ctx, g.Kind, g.Entity)
	if err != nil {
		return nil, err
	}
	return map[string]any{keyRecords: recsJSON(recs)}, nil
}

type fieldHistoryIn struct {
	Kind    string `json:"kind"`
	Entity  string `json:"entity"`
	Path    string `json:"path"`
	ValidAt string `json:"validAt"`
}

type fieldValueJSON struct {
	Present bool `json:"present"`
	Value   any  `json:"value,omitempty"`
}

func fvJSON(v chronicle.FieldValue) fieldValueJSON {
	return fieldValueJSON{Present: v.Present, Value: v.Value}
}

func (e *engine) handleFieldHistory(ctx context.Context, in []byte) (any, error) {
	var f fieldHistoryIn
	if err := json.Unmarshal(in, &f); err != nil {
		return nil, err
	}
	va, err := parseTime(f.ValidAt)
	if err != nil {
		return nil, fmt.Errorf("validAt: %w", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	revs, err := e.log.FieldHistory(ctx, f.Kind, f.Entity, f.Path, chronicle.As{ValidAt: va})
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, len(revs))
	for i := range revs {
		r := &revs[i]
		out[i] = map[string]any{
			keyPath:     r.Path,
			"from":      fvJSON(r.From),
			"to":        fvJSON(r.To),
			keyTxAt:     fmtTime(r.TxAt),
			"validFrom": fmtTime(r.ValidFrom),
			"validTo":   fmtTime(r.ValidTo),
			"actor":     actorJSON{ID: r.Actor.ID, Type: r.Actor.Type, Name: r.Actor.Name},
			"reason":    r.Reason,
			"intent":    r.Intent.String(),
		}
	}
	return map[string]any{"revisions": out}, nil
}

type queryIn struct {
	Kind        string `json:"kind"`
	Entity      string `json:"entity"`
	Actor       string `json:"actor"`
	Intent      string `json:"intent"`
	ValidAt     string `json:"validAt"`
	TxAt        string `json:"txAt"`
	CurrentOnly bool   `json:"currentOnly"`
	Descending  bool   `json:"descending"`
	Limit       int    `json:"limit"`
}

func (e *engine) handleQuery(ctx context.Context, in []byte) (any, error) {
	var q queryIn
	if err := json.Unmarshal(in, &q); err != nil {
		return nil, err
	}
	va, err := parseTime(q.ValidAt)
	if err != nil {
		return nil, fmt.Errorf("validAt: %w", err)
	}
	ta, err := parseTime(q.TxAt)
	if err != nil {
		return nil, fmt.Errorf("txAt: %w", err)
	}
	cq := chronicle.Query{
		Kind:        q.Kind,
		EntityID:    q.Entity,
		ActorID:     q.Actor,
		ValidAt:     va,
		TxAt:        ta,
		CurrentOnly: q.CurrentOnly,
		Descending:  q.Descending,
		Limit:       q.Limit,
	}
	if q.Limit <= 0 {
		cq.Limit = 500
	}
	switch q.Intent {
	case "assert":
		cq.HasIntent, cq.Intent = true, chronicle.IntentAssert
	case "correction":
		cq.HasIntent, cq.Intent = true, chronicle.IntentCorrection
	case "remainder":
		cq.HasIntent, cq.Intent = true, chronicle.IntentRemainder
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	recs, cursor, err := e.log.Query(ctx, cq)
	if err != nil {
		return nil, err
	}
	return map[string]any{keyRecords: recsJSON(recs), "cursor": string(cursor)}, nil
}

// --- clock, reset, scenarios ------------------------------------------------

type clockIn struct {
	T     string `json:"t"`
	Clock string `json:"clock"`
}

func (e *engine) handleSetClock(_ context.Context, in []byte) (any, error) {
	s := string(in)
	// A bare RFC 3339 / date string was passed straight through by input().
	if t, err := parseTime(s); err == nil && s != "" && s != "{}" {
		e.mu.Lock()
		e.clock.Set(t)
		e.mu.Unlock()
		return map[string]any{keyClock: fmtTime(t)}, nil
	}
	var c clockIn
	if err := json.Unmarshal(in, &c); err != nil {
		return nil, err
	}
	raw := c.T
	if raw == "" {
		raw = c.Clock
	}
	t, err := parseTime(raw)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.clock.Set(t)
	e.mu.Unlock()
	return map[string]any{keyClock: fmtTime(t)}, nil
}

func (e *engine) handleReset(_ context.Context, _ []byte) (any, error) {
	e.mu.Lock()
	e.rebuild()
	e.mu.Unlock()
	return map[string]any{"ok": true, keyClock: fmtTime(baseClock())}, nil
}

type scenarioIn struct {
	Name string `json:"name"`
}

func (e *engine) handleLoadScenario(ctx context.Context, in []byte) (any, error) {
	name := string(in)
	if name == "" || name == "{}" || name[0] == '{' {
		var s scenarioIn
		if err := json.Unmarshal(in, &s); err == nil && s.Name != "" {
			name = s.Name
		}
	}
	sc := findScenario(name)
	if sc == nil {
		return nil, fmt.Errorf("%w %q", errUnknownScenario, name)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rebuild()
	if err := sc.run(ctx, e); err != nil {
		return nil, err
	}
	return map[string]any{
		"ok":     true,
		"name":   name,
		"title":  sc.Title,
		"kind":   sc.Kind,
		"entity": sc.Entity,
		keyPath:  sc.Path,
		"focus":  map[string]any{"validAt": fmtTime(sc.FocusValid), keyTxAt: fmtTime(sc.FocusTx)},
		"note":   sc.Note,
	}, nil
}
