package analytics

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aakarim/go-openlore/internal/config"
	"github.com/klauspost/compress/zstd"
)

func TestFileAnalyticsUpgradeRecomputesLegacyMaterialization(t *testing.T) {
	dir := t.TempDir()
	// This filename and five-column result were written by the unversioned
	// store for Params{Extra: {"path": "/docs/a.md"}}.
	legacy := `{"status":"ok","table":{"columns":["path","start","end","last_read_at","reads"],"rows":[["/docs/a.md",1,2,"2026-10-14T00:00:00Z",1]],"total":1}}`
	if err := os.WriteFile(filepath.Join(dir, "least-used-lines-804add92bb4adf0e.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	facts := NewContentFacts(testFS{"/docs/a.md": []byte("one\ntwo\n")})
	current, err := facts.Stat(t.Context(), "/docs/a.md")
	if err != nil {
		t.Fatal(err)
	}
	events := summarySource{{Type: "doc.hit", Time: time.Date(2026, 10, 14, 0, 0, 0, 0, time.UTC), Fields: map[string]any{"path": current.Path, "content_hash": current.ContentHash}}}
	want := Table{Columns: []string{"path", "start", "end", "last_read_at", "reads", "hits"}, Rows: [][]any{{current.Path, 1, 2, (*time.Time)(nil), 0, 1}}, Total: 1}
	for range 2 {
		store, err := OpenFileAggregationStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		registry := NewRegistry(store, func() []string { return []string{"doc.read", "doc.hit"} })
		registry.Bind(events, facts)
		if err := registry.RegisterAll(BuiltinAggregations()); err != nil {
			t.Fatal(err)
		}
		got, err := registry.Run(t.Context(), "least-used-lines", Params{Extra: map[string]string{"path": current.Path}}, RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		assertUsageJSON(t, got.Table, want)
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSQLiteAnalyticsUpgradeInvalidatesOnlyDerivedViewsOnce(t *testing.T) {
	path := t.TempDir() + "/analytics.db"
	store, err := OpenSQLiteAggregationStore(path)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the previous on-disk cache format, without discarding the
	// retained source events or content facts used to rebuild the views.
	_, err = store.db.Exec(`PRAGMA user_version=1;
INSERT INTO dashboard_days VALUES('usage:scope',1,'{}',0);
INSERT INTO dashboard_views VALUES('scope','{}',1,'');
INSERT INTO materializations VALUES('key','size-over-time','{}');
INSERT INTO analytics_events VALUES('event',1,'doc.read','alice','{}');
INSERT INTO files(path,size,mtime_ns,content_hash,computed_at) VALUES('/docs/a.md',3,1,'hash',1);`)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenSQLiteAggregationStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for table, want := range map[string]int{"dashboard_days": 0, "dashboard_views": 0, "materializations": 0, "analytics_events": 1, "files": 1} {
		var count int
		if err := store.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count); err != nil || count != want {
			t.Fatalf("upgraded %s: count=%d want=%d err=%v", table, count, want, err)
		}
	}
	if _, err := store.db.Exec(`INSERT INTO dashboard_days VALUES('usage:scope',1,'{}',0);
INSERT INTO dashboard_views VALUES('scope','{}',1,'');
INSERT INTO materializations VALUES('key','size-over-time','{}');`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenSQLiteAggregationStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, table := range []string{"dashboard_days", "dashboard_views", "materializations"} {
		var count int
		if err := store.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count); err != nil || count != 1 {
			t.Fatalf("reopen discarded current %s: count=%d err=%v", table, count, err)
		}
	}
}

func TestSQLiteLegacyOwnershipMigration(t *testing.T) {
	for _, scanState := range []string{"ready", "updating", "failed"} {
		t.Run(scanState, func(t *testing.T) {
			path := t.TempDir() + "/legacy.db"
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec(`CREATE TABLE facts_scan_state (
id INTEGER PRIMARY KEY, generation INTEGER NOT NULL, state TEXT NOT NULL,
started_at INTEGER NOT NULL, completed_at INTEGER NOT NULL DEFAULT 0,
error TEXT NOT NULL DEFAULT '', scope_hash TEXT NOT NULL);
INSERT INTO facts_scan_state VALUES(1,3,?,1,2,'','original')`, scanState)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			store, err := OpenSQLiteAggregationStore(path)
			if err != nil {
				t.Fatal(err)
			}
			state, err := newSQLiteFactsIndex(store).ScanState(context.Background())
			if err != nil || state.ScopeCompatible != (scanState == "ready") {
				t.Fatalf("migrated %s: %+v err=%v", scanState, state, err)
			}
			if state.Processed != 0 || state.Skipped != 0 {
				t.Fatalf("legacy progress did not default to zero: %+v", state)
			}
			// A subsequent open must not backfill again and bless a new hash.
			if _, err := store.db.Exec(`UPDATE facts_scan_state SET scope_hash='changed',state='ready',processed=17,skipped=2`); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err = OpenSQLiteAggregationStore(path)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			state, err = newSQLiteFactsIndex(store).ScanState(context.Background())
			if err != nil || state.ScopeCompatible {
				t.Fatalf("reopen blessed incompatible scope: %+v err=%v", state, err)
			}
			if state.Processed != 17 || state.Skipped != 2 {
				t.Fatalf("reopen lost durable progress: %+v", state)
			}
		})
	}
}

func TestSQLiteAggregationStoreConcurrentAndPersistent(t *testing.T) {
	path := t.TempDir() + "/materializations.db"
	store, err := OpenSQLiteAggregationStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := Params{Limit: i}
			m := Materialized{Table: Table{Rows: [][]any{{strings.Repeat("x", 64*1024)}}}}
			if err := store.Put(ctx, "large", p, m); err != nil {
				t.Errorf("put %d: %v", i, err)
				return
			}
			if _, ok, err := store.Get(ctx, "large", p); err != nil || !ok {
				t.Errorf("get %d: ok=%v err=%v", i, ok, err)
			}
		}(i)
	}
	wg.Wait()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenSQLiteAggregationStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got, ok, err := store.Get(ctx, "large", Params{Limit: 19}); err != nil || !ok || len(got.Table.Rows) != 1 {
		t.Fatalf("persistent get: ok=%v rows=%d err=%v", ok, len(got.Table.Rows), err)
	}
	if err := store.Invalidate(ctx, "large"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.Get(ctx, "large", Params{Limit: 19}); err != nil || ok {
		t.Fatalf("invalidated value: ok=%v err=%v", ok, err)
	}
}

type memoryRemote map[string][]byte

func (m memoryRemote) Put(_ context.Context, key string, r io.Reader, _ int64) error {
	b, err := io.ReadAll(r)
	m[key] = b
	return err
}
func (m memoryRemote) List(_ context.Context, prefix string) ([]string, error) {
	var out []string
	for key := range m {
		if strings.HasPrefix(key, prefix) {
			out = append(out, key)
		}
	}
	return out, nil
}
func (m memoryRemote) Get(_ context.Context, key string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(m[key])), nil
}

func TestRemoteSourceRangesSealedZstdDedupAndOrder(t *testing.T) {
	at := time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
	one := Event{ID: "one", Time: at.Add(time.Minute), Type: "read", Principal: "p"}
	two := Event{ID: "two", Time: at, Type: "read", Principal: "p"}
	line := func(events ...Event) []byte {
		var b bytes.Buffer
		for _, event := range events {
			json.NewEncoder(&b).Encode(event)
		}
		return b.Bytes()
	}
	remote := memoryRemote{"events/2026-09-15/000-100.jsonl": line(one)}
	var compressed bytes.Buffer
	zw, _ := zstd.NewWriter(&compressed)
	_, _ = zw.Write(line(one, two))
	_ = zw.Close()
	remote["events/2026-09-15/events-2026-09-15.jsonl.zst"] = compressed.Bytes()
	remote["events/2026-09-15/late.jsonl"] = line(Event{ID: "late", Time: at, Type: "read", Principal: "p"})
	remote["events/2026-09-16/000-100.jsonl"] = line(one)
	var got []string
	err := NewRemoteSource(remote, "events/").Scan(context.Background(), EventFilter{Types: []string{"read"}}, func(e Event) error { got = append(got, e.ID); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "one,two,late,one" {
		t.Fatalf("events=%v, want deterministic deduplication scoped to each day", got)
	}
}

func TestServiceRebuildsFromRemoteAfterLocalLoss(t *testing.T) {
	remote := memoryRemote{}
	event := Event{ID: "remote-command", Time: time.Now().UTC(), Type: "command.exec", Transport: "mcp", Fields: map[string]any{"command": "stat"}}
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(event); err != nil {
		t.Fatal(err)
	}
	remote["events/2026-09-15/000-100.jsonl"] = body.Bytes()
	service, err := New(config.AnalyticsConfig{Dir: t.TempDir(), Log: config.AnalyticsLogConfig{Compress: "none"}}, Deps{Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close(context.Background())
	params := Params{Since: event.Time.Add(-time.Hour), Until: event.Time.Add(time.Hour), Limit: 100}
	if err := service.store.Put(context.Background(), "top-commands", params, Materialized{Status: StatusOK, Table: Table{Rows: [][]any{{"stale"}}}}); err != nil {
		t.Fatal(err)
	}
	if err := service.RebuildFromRemote(context.Background()); err != nil {
		t.Fatal(err)
	}
	materialized, err := service.Registry().Run(context.Background(), "top-commands", params, RunOptions{})
	if err != nil || materialized.Status != StatusOK || len(materialized.Table.Rows) != 1 || materialized.Table.Rows[0][0] != "stat" {
		t.Fatalf("rebuilt aggregation = %#v, err=%v", materialized, err)
	}
	if err := service.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	service.Aggregator().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if strings.Contains(response.Body.String(), `openlore_commands_total{command="stat"`) {
		t.Fatalf("durable replay contaminated restart-reset live metrics:\n%s", response.Body.String())
	}
	var restored int
	if err := service.EventSource().Scan(context.Background(), EventFilter{Types: []string{"command.exec"}}, func(Event) error { restored++; return nil }); err != nil || restored != 1 {
		t.Fatalf("restored local events = %d, err=%v", restored, err)
	}
}
