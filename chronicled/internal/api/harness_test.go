package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zkrebbekx/chronicle"

	"github.com/zkrebbekx/chronicle/chronicled/internal/auth"
)

// The fast-path harness: the full HTTP handler over MemStore and MemKeyring.
// No database, no network beyond the loopback httptest server — the same
// handler code production runs, over the reference store.

const (
	writerToken = "writer-secret-token"
	adminToken  = "admin-secret-token"
)

func writerActor() chronicle.Actor {
	return chronicle.Actor{ID: "svc-writer", Type: "service", Name: "Writer Service"}
}

func adminActor() chronicle.Actor {
	return chronicle.Actor{ID: "u-admin", Type: "user", Name: "Admin User"}
}

func testAuth(t *testing.T) *auth.Authenticator {
	t.Helper()
	a, err := auth.New([]auth.Credential{
		{Token: writerToken, Principal: auth.Principal{Actor: writerActor(), Role: auth.RoleWriter}},
		{Token: adminToken, Principal: auth.Principal{Actor: adminActor(), Role: auth.RoleAdmin}},
	})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	return a
}

type harness struct {
	t       *testing.T
	srv     *httptest.Server
	log     *chronicle.Log
	store   *chronicle.MemStore
	keyring *chronicle.MemKeyring
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// aheadClock is the clock the retention sweep reads in tests: an hour ahead
// of the wall clock. It ages every superseded record past a 1ns KeepFor
// without a sleep, and puts a released hold in the past whatever the skew
// between this process and the database.
func aheadClock() chronicle.Clock {
	return chronicle.ClockFunc(func() time.Time { return time.Now().Add(time.Hour).UTC() })
}

// newHarness serves a log over a MemStore. The log always has a keyring;
// opts adds to it.
func newHarness(t *testing.T, opts ...chronicle.Option) *harness {
	t.Helper()
	store := chronicle.NewMemStore()
	keyring := chronicle.NewMemKeyring()
	log := chronicle.NewLog(store, append([]chronicle.Option{chronicle.WithKeyring(keyring)}, opts...)...)
	handler := NewHandler(Deps{
		Log:     log,
		Store:   store,
		Keyring: keyring,
		Auth:    testAuth(t),
		Logger:  discardLogger(),
		Clock:   aheadClock(),
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &harness{t: t, srv: srv, log: log, store: store, keyring: keyring}
}

// request performs one HTTP call. body may be nil, a raw string, or a value
// to marshal as JSON. An empty token sends no Authorization header.
func (h *harness) request(method, path, token string, body any) (resp response, respBody []byte) {
	h.t.Helper()
	return doRequest(h.t, h.srv, method, path, token, body)
}

func doRequest(t *testing.T, srv *httptest.Server, method, path, token string, body any) (resp response, respBody []byte) {
	t.Helper()
	var rdr io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rdr = strings.NewReader(b)
	default:
		buf, err := json.Marshal(b)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		rdr = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if rdr != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	httpResp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = httpResp.Body.Close() }()
	data, err := io.ReadAll(httpResp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return response{StatusCode: httpResp.StatusCode, Header: httpResp.Header}, data
}

// response is the part of an HTTP response a test reads besides the body.
// doRequest reads and closes the body before it returns.
type response struct {
	StatusCode int
	Header     http.Header
}

// decode unmarshals a response body, failing the test on garbage.
func decode(t *testing.T, data []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatalf("unmarshal response %q: %v", data, err)
	}
}

// wantStatus asserts a status code, printing the body on mismatch.
func wantStatus(t *testing.T, resp response, body []byte, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("status = %d, want %d; body: %s", resp.StatusCode, want, body)
	}
}

// wantError asserts the error contract: the given status, the given code,
// and a JSON body carrying both.
func wantError(t *testing.T, resp response, body []byte, status int, code string) errorBody {
	t.Helper()
	wantStatus(t, resp, body, status)
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("error Content-Type = %q, want application/json; body: %s", ct, body)
	}
	var eb errorBody
	decode(t, body, &eb)
	if eb.Code != code {
		t.Fatalf("error code = %q, want %q; body: %s", eb.Code, code, body)
	}
	if eb.Error == "" {
		t.Fatalf("error body has no message: %s", body)
	}
	return eb
}
