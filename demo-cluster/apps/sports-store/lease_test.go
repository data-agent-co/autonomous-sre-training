package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Runs against a real Postgres when TEST_DATABASE_URL is set, e.g.
//
//	podman run -d --rm --name lease-test -e POSTGRES_PASSWORD=pw -p 55432:5432 postgres:17-alpine
//	TEST_DATABASE_URL=postgres://postgres:pw@localhost:55432/postgres go test -run Lease ./...
func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM job_leases`); err != nil {
		t.Fatal(err)
	}
	return pool
}

// fakePods serves the pods API for a set of live pod names.
type fakePods struct {
	mu   sync.Mutex
	live map[string]bool
}

func (f *fakePods) set(name string, alive bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.live[name] = alive
}

func (f *fakePods) lookup(t *testing.T) *podLookup {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.live[filepath.Base(r.URL.Path)] {
			w.Write([]byte(`{"metadata":{}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	tok := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tok, []byte("t"), 0o600)
	return &podLookup{client: srv.Client(), base: srv.URL + "/pods/", tokenFile: tok}
}

func expire(t *testing.T, db *pgxpool.Pool) {
	t.Helper()
	if _, err := db.Exec(context.Background(),
		`UPDATE job_leases SET renewed_at = now() - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
}

func TestLeaseLifecycle(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	pods := &fakePods{live: map[string]bool{"a": true, "b": true}}
	lk := pods.lookup(t)
	newLease := func(id string) *lease { return &lease{db: db, job: "test", identity: id, pods: lk} }

	a, b := newLease("a"), newLease("b")
	if !a.tick(ctx) {
		t.Fatal("a: first pod didn't get the lease")
	}
	if a.resumed {
		t.Error("a: a fresh acquisition counted as resumed")
	}
	if b.tick(ctx) {
		t.Fatal("b: got a lease a holds")
	}

	// a's container is OOMKilled and in back-off: the lease lapses, but its
	// pod still exists, so b must not take it.
	expire(t, db)
	if b.tick(ctx) {
		t.Fatal("b: took the lease from a pod that is only restarting")
	}
	// a's container restarts (same pod name): it gets the lease back.
	a2 := newLease("a")
	if !a2.tick(ctx) || !a2.resumed {
		t.Fatalf("a restarted: held=%v resumed=%v, want both true", a2.held, a2.resumed)
	}

	// a's pod is deleted: once the lease lapses, b takes it.
	pods.set("a", false)
	if b.tick(ctx) {
		t.Fatal("b: took a lease that hasn't lapsed yet")
	}
	expire(t, db)
	if !b.tick(ctx) {
		t.Fatal("b: didn't take the lease from a deleted pod")
	}
	if b.resumed {
		t.Error("b: a takeover counted as resumed")
	}

	// A clean shutdown hands it over at once (the pod is terminating).
	c := newLease("c")
	pods.set("b", false)
	b.release(ctx)
	if !c.tick(ctx) {
		t.Fatal("c: didn't get a released lease")
	}
}

func TestReconcileRunResumesUnfinished(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	if _, err := db.Exec(ctx, `UPDATE demo_settings SET reconcile_working_set_mb = 2`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec(ctx, `UPDATE demo_settings SET reconcile_working_set_mb = DEFAULT`) })

	l := &lease{db: db, job: reconcileJob, identity: "a"}
	if !l.tick(ctx) {
		t.Fatal("no lease")
	}
	r := &reconciler{db: db, lease: l}
	if err := r.run(ctx); err != nil {
		t.Fatal(err)
	}
	var finished bool
	db.QueryRow(ctx, `SELECT run_finished_at >= run_started_at FROM job_leases WHERE job = $1`, reconcileJob).Scan(&finished)
	if !finished {
		t.Fatal("run not marked finished")
	}

	// Simulate a run killed part-way, then a restarted container.
	db.Exec(ctx, `UPDATE job_leases SET run_started_at = now() WHERE job = $1`, reconcileJob)
	var unfinished bool
	err := db.QueryRow(ctx, `
		SELECT run_started_at IS NOT NULL AND (run_finished_at IS NULL OR run_finished_at < run_started_at)
		FROM job_leases WHERE job = $1`, reconcileJob).Scan(&unfinished)
	if err != nil || !unfinished {
		t.Fatalf("unfinished=%v err=%v, want an unfinished run", unfinished, err)
	}
	l2 := &lease{db: db, job: reconcileJob, identity: "a"}
	if !l2.tick(ctx) || !l2.resumed {
		t.Fatal("restarted holder didn't resume the lease")
	}
	r2 := &reconciler{db: db, lease: l2}
	if err := r2.run(ctx); err != nil {
		t.Fatal(err)
	}
}
