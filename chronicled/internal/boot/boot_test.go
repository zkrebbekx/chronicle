package boot

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/zkrebbekx/chronicle/chronicled/internal/config"
)

// TestRunEndToEnd boots the whole service against a live Postgres — config,
// migration, HTTP, auth, one write, graceful shutdown — gated on
// CHRONICLE_TEST_DSN. This is the one test that exercises the composition
// root itself.
func TestRunEndToEnd(t *testing.T) {
	t.Run("given a live Postgres and a valid configuration", func(t *testing.T) {
		dsn := os.Getenv("CHRONICLE_TEST_DSN")
		if dsn == "" {
			t.Skip("CHRONICLE_TEST_DSN not set; skipping boot integration test")
		}

		// Isolate in a dedicated schema via search_path, dropped afterwards.
		schema := fmt.Sprintf("chronicled_boot_%d", time.Now().UnixNano())
		admin, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = admin.Close() }()
		_, err = admin.ExecContext(t.Context(), `CREATE SCHEMA "`+schema+`"`)
		if err != nil {
			t.Fatalf("create schema: %v", err)
		}
		defer func() {
			_, dropErr := admin.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS "`+schema+`" CASCADE`)
			if dropErr != nil {
				t.Errorf("drop schema: %v", dropErr)
			}
		}()
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatalf("parse DSN: %v", err)
		}
		q := u.Query()
		q.Set("options", "-csearch_path="+schema)
		u.RawQuery = q.Encode()

		cfg := config.Config{
			DSN:  u.String(),
			Addr: "127.0.0.1:0",
			Tokens: []config.Token{
				{Token: "boot-writer", Role: "writer", Actor: config.Actor{ID: "svc-boot", Type: "service", Name: "Boot Test"}},
			},
			Chaining:        true,
			Migrate:         true,
			LogLevel:        slog.LevelInfo,
			ReadTimeout:     5 * time.Second,
			WriteTimeout:    10 * time.Second,
			IdleTimeout:     30 * time.Second,
			ShutdownTimeout: 5 * time.Second,
		}

		ctx, cancel := context.WithCancel(t.Context())
		addrCh := make(chan net.Addr, 1)
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)),
				func(a net.Addr) { addrCh <- a })
		}()

		var base string
		select {
		case a := <-addrCh:
			base = "http://" + a.String()
		case runErr := <-done:
			t.Fatalf("Run returned before listening: %v", runErr)
		case <-time.After(15 * time.Second):
			t.Fatal("service did not start listening")
		}

		// do sends req and returns the status and the whole body.
		do := func(req *http.Request) (status int, body []byte) {
			t.Helper()
			resp, doErr := http.DefaultClient.Do(req)
			if doErr != nil {
				t.Fatalf("%s %s: %v", req.Method, req.URL.Path, doErr)
			}
			defer func() { _ = resp.Body.Close() }()
			body, _ = io.ReadAll(resp.Body)
			return resp.StatusCode, body
		}
		get := func(path, token string) (status int, body []byte) {
			t.Helper()
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path, http.NoBody)
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			return do(req)
		}

		// Liveness and readiness, unauthenticated.
		if status, body := get("/healthz", ""); status != http.StatusOK {
			t.Fatalf("healthz = %d: %s", status, body)
		}
		if status, body := get("/readyz", ""); status != http.StatusOK {
			t.Fatalf("readyz = %d: %s", status, body)
		}

		// One authenticated write and read through the booted stack, proving
		// migration ran and the token table works.
		putBody := strings.NewReader(`{"data":{"v":1},"validFrom":"2026-01-01T00:00:00Z"}`)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/v1/thing/x/records", putBody)
		req.Header.Set("Authorization", "Bearer boot-writer")
		req.Header.Set("Content-Type", "application/json")
		status, created := do(req)
		if status != http.StatusCreated {
			t.Fatalf("write = %d: %s", status, created)
		}
		var result createdBody
		err = json.Unmarshal(created, &result)
		if err != nil {
			t.Fatalf("unmarshal %s: %v", created, err)
		}
		if result.Record.Actor.ID != "svc-boot" {
			t.Fatalf("actor = %q, want the token's actor", result.Record.Actor.ID)
		}
		if status, body := get("/v1/thing/x", "boot-writer"); status != http.StatusOK {
			t.Fatalf("read back = %d: %s", status, body)
		}

		// Graceful shutdown: cancelling the context drains and returns nil.
		cancel()
		select {
		case runErr := <-done:
			if runErr != nil {
				t.Fatalf("Run = %v, want clean shutdown", runErr)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Run did not return after cancellation")
		}
	})
}

// TestRunFailsFastOnBadDatabase: an unreachable database is a boot error
// with an actionable message, not a server that limps up.
func TestRunFailsFastOnBadDatabase(t *testing.T) {
	t.Run("given a database that cannot be reached", func(t *testing.T) {
		cfg := config.Config{
			DSN:  "postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable",
			Addr: "127.0.0.1:0",
			Tokens: []config.Token{
				{Token: "t", Role: "writer", Actor: config.Actor{ID: "a"}},
			},
			ReadTimeout:     time.Second,
			WriteTimeout:    time.Second,
			IdleTimeout:     time.Second,
			ShutdownTimeout: time.Second,
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		err := Run(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
		if err == nil {
			t.Fatal("Run succeeded against an unreachable database")
		}
		if !strings.Contains(err.Error(), config.EnvDSN) {
			t.Fatalf("error %q does not point at %s", err, config.EnvDSN)
		}
	})
}

// TestRunRejectsBadCredentials: the auth table is validated before anything
// touches the network.
func TestRunRejectsBadCredentials(t *testing.T) {
	t.Run("given a token table that is not valid", func(t *testing.T) {
		cfg := config.Config{
			DSN:    "postgres://x@localhost/x",
			Tokens: []config.Token{{Token: "t", Role: "sudo", Actor: config.Actor{ID: "a"}}},
		}
		if err := Run(t.Context(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil); err == nil {
			t.Fatal("Run accepted an unknown role")
		}
	})
}

// createdBody is the part of a write's response the boot test reads.
type createdBody struct {
	Record createdRecord `json:"record"`
}

type createdRecord struct {
	Actor createdActor `json:"actor"`
}

type createdActor struct {
	ID string `json:"id"`
}
