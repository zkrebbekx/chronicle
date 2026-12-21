package api

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/zkrebbekx/chronicle"
	"github.com/zkrebbekx/chronicle/pgstore"
)

// The integration suite: the same HTTP handler over a live Postgres, gated on
// CHRONICLE_TEST_DSN and skipping cleanly without it. Each test isolates in
// its own schema, dropped afterwards, mirroring pgstore's own suite.

func pgHarness(t *testing.T, opts ...chronicle.Option) *struct {
	srv *httptest.Server
	log *chronicle.Log
} {
	t.Helper()
	dsn := os.Getenv("CHRONICLE_TEST_DSN")
	if dsn == "" {
		t.Skip("CHRONICLE_TEST_DSN not set; skipping Postgres integration test")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	err = db.PingContext(ctx)
	if err != nil {
		t.Fatalf("ping: %v", err)
	}

	schema := fmt.Sprintf("chronicled_it_%d", time.Now().UnixNano())
	_, err = db.ExecContext(ctx, `CREATE SCHEMA "`+schema+`"`)
	if err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		// t.Context() is already cancelled when cleanups run.
		_, dropErr := db.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS "`+schema+`" CASCADE`)
		if dropErr != nil {
			t.Errorf("drop schema: %v", dropErr)
		}
	})

	store, err := pgstore.New(db, pgstore.WithSchema(schema))
	if err != nil {
		t.Fatalf("pgstore.New: %v", err)
	}
	err = store.Migrate(ctx)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	keyring, err := pgstore.NewKeyring(db, pgstore.WithSchema(schema))
	if err != nil {
		t.Fatalf("pgstore.NewKeyring: %v", err)
	}
	err = keyring.Migrate(ctx)
	if err != nil {
		t.Fatalf("migrate keyring: %v", err)
	}

	opts = append([]chronicle.Option{chronicle.WithKeyring(keyring)}, opts...)
	log := chronicle.NewLog(store, opts...)
	srv := httptest.NewServer(NewHandler(Deps{
		Log:     log,
		Store:   store,
		Keyring: keyring,
		Auth:    testAuth(t),
		Logger:  discardLogger(),
		Ready:   db.PingContext,
		Clock:   aheadClock(),
	}))
	t.Cleanup(srv.Close)
	return &struct {
		srv *httptest.Server
		log *chronicle.Log
	}{srv, log}
}

// TestPGBitemporalFlagship is the flagship scenario against the real store:
// put, retroactive correct, read pinned to the original belief.
func TestPGBitemporalFlagship(t *testing.T) {
	t.Run("given a Postgres-backed server and a retroactive correction", func(t *testing.T) {
		h := pgHarness(t)

		resp, body := doRequest(t, h.srv, "POST", "/v1/employee/alice/records", writerToken,
			putBody(`{"salary":50000}`, "2026-03-01T00:00:00Z"))
		wantStatus(t, resp, body, http.StatusCreated)
		var put resultDTO
		decode(t, body, &put)

		// pgstore assigns transaction time database-side and truncates to
		// microseconds; the returned instant must reflect that.
		txAt, err := time.Parse(time.RFC3339Nano, put.TxAt)
		if err != nil {
			t.Fatalf("txAt %q: %v", put.TxAt, err)
		}
		if txAt.Nanosecond()%1000 != 0 {
			t.Fatalf("txAt %v has sub-microsecond precision; pgstore should truncate", txAt)
		}

		resp, body = doRequest(t, h.srv, "POST", "/v1/employee/alice/corrections", writerToken,
			putBody(`{"salary":55000}`, "2026-03-01T00:00:00Z"))
		wantStatus(t, resp, body, http.StatusCreated)

		march := "2026-03-15T00:00:00Z"
		resp, body = doRequest(t, h.srv, "GET", "/v1/employee/alice?validAt="+march, writerToken, nil)
		wantStatus(t, resp, body, http.StatusOK)
		var now recordDTO
		decode(t, body, &now)
		if !strings.Contains(string(now.Data), "55000") {
			t.Fatalf("current belief = %s", now.Data)
		}

		resp, body = doRequest(t, h.srv, "GET",
			"/v1/employee/alice?validAt="+march+"&txAt="+url.QueryEscape(put.TxAt), writerToken, nil)
		wantStatus(t, resp, body, http.StatusOK)
		var then recordDTO
		decode(t, body, &then)
		if !strings.Contains(string(then.Data), "50000") {
			t.Fatalf("pinned belief = %s, want the original 50000", then.Data)
		}
		if then.ID != put.Record.ID {
			t.Fatalf("pinned read = %s, want %s", then.ID, put.Record.ID)
		}
	})
}

// TestPGFieldHistoryFlagship is the single-field audit trail end to end over
// the real store: a salary asserted, then retroactively corrected, then walked
// on the transaction axis at a fixed valid point. Two changes come back, the
// assertion and the correction, each attributed and stamped from the database
// clock.
func TestPGFieldHistoryFlagship(t *testing.T) {
	t.Run("given a Postgres-backed server and a corrected salary", func(t *testing.T) {
		h := pgHarness(t)

		resp, body := doRequest(t, h.srv, "POST", "/v1/employee/frank/records", writerToken,
			putBody(`{"salary":50000,"title":"Engineer"}`, "2026-03-01T00:00:00Z"))
		wantStatus(t, resp, body, http.StatusCreated)
		var put resultDTO
		decode(t, body, &put)

		resp, body = doRequest(t, h.srv, "POST", "/v1/employee/frank/corrections", adminToken,
			putBody(`{"salary":55000,"title":"Engineer"}`, "2026-03-01T00:00:00Z"))
		wantStatus(t, resp, body, http.StatusCreated)
		var corr resultDTO
		decode(t, body, &corr)

		march := "2026-03-15T00:00:00Z"
		resp, body = doRequest(t, h.srv, "GET",
			"/v1/employee/frank/field-history?path="+url.QueryEscape("/salary")+"&validAt="+march,
			writerToken, nil)
		wantStatus(t, resp, body, http.StatusOK)
		var fh fieldHistoryResponse
		decode(t, body, &fh)

		if len(fh.Changes) != 2 {
			t.Fatalf("changes = %d, want 2: %s", len(fh.Changes), body)
		}
		if fh.Changes[0].From.Present || string(fh.Changes[0].To.Value) != "50000" ||
			fh.Changes[0].Intent != "assert" || fh.Changes[0].Actor.ID != writerActor().ID ||
			fh.Changes[0].TxAt != put.TxAt {
			t.Fatalf("first change = %+v, want absent -> 50000 asserted by the writer at %s", fh.Changes[0], put.TxAt)
		}
		if string(fh.Changes[1].From.Value) != "50000" || string(fh.Changes[1].To.Value) != "55000" ||
			fh.Changes[1].Intent != "correction" || fh.Changes[1].Actor.ID != adminActor().ID ||
			fh.Changes[1].TxAt != corr.TxAt {
			t.Fatalf("second change = %+v, want 50000 -> 55000 corrected by the admin at %s", fh.Changes[1], corr.TxAt)
		}

		// The title never changed, so its history is a single appearance — the field
		// isolation the whole feature promises, proven on the real store.
		resp, body = doRequest(t, h.srv, "GET",
			"/v1/employee/frank/field-history?path="+url.QueryEscape("/title")+"&validAt="+march,
			writerToken, nil)
		wantStatus(t, resp, body, http.StatusOK)
		decode(t, body, &fh)
		if len(fh.Changes) != 1 {
			t.Fatalf("title changes = %d, want 1 — the title never changed", len(fh.Changes))
		}
	})
}

// TestPGCursorPassThrough: the HTTP pagination walk equals the library walk
// with keyset pagination pushed down into SQL.
func TestPGCursorPassThrough(t *testing.T) {
	t.Run("given a Postgres-backed server and more records than one page holds", func(t *testing.T) {
		h := pgHarness(t)
		ctx := t.Context()

		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		for i := range 8 {
			_, err := h.log.Put(ctx, "widget", fmt.Sprintf("e-%d", i%3),
				fmt.Appendf(nil, `{"n":%d}`, i), base.AddDate(0, 0, i), time.Time{}, writerActor())
			if err != nil {
				t.Fatalf("seed %d: %v", i, err)
			}
		}

		var want []string
		var cursor chronicle.Cursor
		for {
			page, next, err := h.log.Query(ctx, chronicle.Query{Kind: "widget", Limit: 3, After: cursor})
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range page {
				want = append(want, string(r.ID))
			}
			if next.IsZero() {
				break
			}
			cursor = next
		}

		var got []string
		cursorParam := ""
		for pages := 0; ; pages++ {
			if pages > 20 {
				t.Fatal("walk did not terminate")
			}
			path := "/v1/records?kind=widget&limit=3"
			if cursorParam != "" {
				path += "&cursor=" + url.QueryEscape(cursorParam)
			}
			resp, body := doRequest(t, h.srv, "GET", path, writerToken, nil)
			wantStatus(t, resp, body, http.StatusOK)
			var page recordsResponse
			decode(t, body, &page)
			for _, r := range page.Records {
				got = append(got, r.ID)
			}
			if page.Cursor == "" {
				break
			}
			cursorParam = page.Cursor
		}

		// 8 asserts plus the remainders their supersessions produced; the exact
		// total belongs to the library. What this test owns is the equality of
		// the two walks.
		if len(got) != len(want) || len(got) < 8 {
			t.Fatalf("HTTP walk %d records, library walk %d", len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("record %d: HTTP %s, library %s", i, got[i], want[i])
			}
		}
	})
}

// TestPGComplianceRoundTrip: holds, retention with withholding, shredding and
// chain verification against the real store in one flow.
func TestPGComplianceRoundTrip(t *testing.T) {
	t.Run("given a Postgres-backed server with chaining on", func(t *testing.T) {
		h := pgHarness(t, chronicle.WithChaining()) // chaining on

		// Two versions so one is superseded and sweepable.
		resp, body := doRequest(t, h.srv, "POST", "/v1/patient/p1/records", writerToken, map[string]any{
			"data": map[string]any{"status": "admitted"}, "validFrom": "2026-01-01T00:00:00Z",
			"subject": "subj-p1",
		})
		wantStatus(t, resp, body, http.StatusCreated)
		resp, body = doRequest(t, h.srv, "POST", "/v1/patient/p1/records", writerToken, map[string]any{
			"data": map[string]any{"status": "discharged"}, "validFrom": "2026-01-01T00:00:00Z",
			"subject": "subj-p1",
		})
		wantStatus(t, resp, body, http.StatusCreated)

		// Chain verifies over the ciphertext.
		resp, body = doRequest(t, h.srv, "GET", "/v1/patient/p1/verify", adminToken, nil)
		wantStatus(t, resp, body, http.StatusOK)
		var report verifyDTO
		decode(t, body, &report)
		if !report.Intact || report.ChainedRecords != 2 {
			t.Fatalf("verify = %+v", report)
		}

		// Hold, then sweep: withheld. PlacedAt comes from the database clock.
		resp, body = doRequest(t, h.srv, "POST", "/v1/holds", adminToken, map[string]any{
			"id": "pg-hold", "kind": "patient", "effectiveFrom": "2025-01-01T00:00:00Z",
		})
		wantStatus(t, resp, body, http.StatusCreated)
		var placed holdDTO
		decode(t, body, &placed)
		if placed.PlacedAt == "" || placed.PlacedBy.ID != adminActor().ID {
			t.Fatalf("hold = %+v", placed)
		}

		sweep := map[string]any{
			"policies": []map[string]string{{"kind": "patient", "keepFor": "1ns"}},
			"dryRun":   false,
		}
		resp, body = doRequest(t, h.srv, "POST", "/v1/retention/sweep", adminToken, sweep)
		wantStatus(t, resp, body, http.StatusOK)
		var withheld reportDTO
		decode(t, body, &withheld)
		if withheld.Kinds[0].Deleted != 0 || len(withheld.Kinds[0].Withheld) != 1 {
			t.Fatalf("hold did not withhold: %+v", withheld.Kinds)
		}

		// Release and sweep for real: the chained record leaves a tombstone and
		// the chain still verifies across the gap.
		resp, body = doRequest(t, h.srv, "POST", "/v1/holds/pg-hold/release", adminToken, map[string]any{})
		wantStatus(t, resp, body, http.StatusOK)
		// ReleasedAt is stamped by the database clock while the sweep's "now"
		// comes from aheadClock, an hour later, so skew between the two cannot
		// leave the hold notionally active. retain.Execute documents that skew.
		resp, body = doRequest(t, h.srv, "POST", "/v1/retention/sweep", adminToken, sweep)
		wantStatus(t, resp, body, http.StatusOK)
		var exec reportDTO
		decode(t, body, &exec)
		if !exec.Executed || exec.Kinds[0].Deleted != 1 || exec.Kinds[0].Tombstones != 1 {
			t.Fatalf("execute = %+v", exec.Kinds)
		}
		resp, body = doRequest(t, h.srv, "GET", "/v1/patient/p1/verify", adminToken, nil)
		wantStatus(t, resp, body, http.StatusOK)
		decode(t, body, &report)
		if !report.Intact || report.Tombstones != 1 || report.ChainedRecords != 1 {
			t.Fatalf("post-sweep verify = %+v", report)
		}

		// Shred the subject; the read fails loudly, structure survives.
		resp, body = doRequest(t, h.srv, "POST", "/v1/subjects/subj-p1/destroy-key", adminToken, nil)
		wantStatus(t, resp, body, http.StatusOK)
		resp, body = doRequest(t, h.srv, "GET", "/v1/patient/p1", writerToken, nil)
		wantError(t, resp, body, http.StatusGone, "shredded")
		resp, body = doRequest(t, h.srv, "GET", "/v1/patient/p1/history", writerToken, nil)
		wantStatus(t, resp, body, http.StatusOK)
		var hist recordsResponse
		decode(t, body, &hist)
		if len(hist.Records) != 1 || hist.Records[0].DataBase64 == "" {
			t.Fatalf("post-shred history = %+v", hist.Records)
		}
		// Shredding broke no chain: the hash covers ciphertext.
		resp, body = doRequest(t, h.srv, "GET", "/v1/patient/p1/verify", adminToken, nil)
		wantStatus(t, resp, body, http.StatusOK)
		decode(t, body, &report)
		if !report.Intact {
			t.Fatalf("shredding broke the chain: %+v", report)
		}
	})
}
