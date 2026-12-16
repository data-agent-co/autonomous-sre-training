package main

import (
	"context"
	"log/slog"
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The inventory reconcile job runs in one web app pod at a time: the pod
// holding the "inventory-reconcile" lease (see lease.go). Every
// reconcileInterval it loads a snapshot of stock and recent sales and checks
// them (no product below zero; units sold in the last 24 hours).
//
// The snapshot's in-memory size is demo_settings.reconcile_working_set_mb.
// It is loaded at reconcileLoadRate, held while the checks run, then freed,
// so a normal run shows as a small, short bump in the pod's memory. The
// OOMKill scenario (scenarios/oomkill.sh) raises the working set past the
// container's memory limit: the holder's memory climbs for a few tens of
// seconds and the kernel OOMKills it. The container restarts in the same
// pod, keeps the lease, and resumes the unfinished run at once (loading the
// whole snapshot in about a second), so it is OOMKilled again before it is
// Ready and the pod ends up in CrashLoopBackOff. The other pods keep serving.
//
// Deleting that pod (or restarting the Deployment) moves the lease, and the
// job with it, to another pod, which then fails the same way. Giving the
// container more memory than the working set needs fixes it.
const (
	reconcileJob      = "inventory-reconcile"
	reconcileInterval = 30 * time.Second // from the end of one run to the start of the next
	reconcileLoadRate = 8 << 20          // bytes per second while loading the snapshot
	resumeLoadTime    = time.Second      // a resumed run loads the whole snapshot this fast
	loadTick          = 250 * time.Millisecond
	snapshotChunk     = 1 << 20
	memPageSize       = 4096
	maxWorkingSetMB   = 4096 // sanity cap
)

var (
	reconcileRuns = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "sports_store_inventory_reconcile_runs_total",
		Help: "Inventory reconcile runs finished by this pod, by result (success, error).",
	}, []string{"result"})

	reconcileLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "sports_store_inventory_reconcile_last_success_timestamp_seconds",
		Help: "Unix time of this pod's last successful inventory reconcile run (0 if none).",
	})
)

func init() {
	for _, r := range []string{"success", "error"} {
		reconcileRuns.WithLabelValues(r)
	}
}

type reconciler struct {
	db    *pgxpool.Pool
	lease *lease
	held  atomic.Bool
	runs  int // runs started by this process
}

// runReconciler keeps the lease and runs the job while this pod holds it,
// until ctx ends. Call it in its own goroutine.
func runReconciler(ctx context.Context, db *pgxpool.Pool) {
	name, err := podName()
	if err != nil {
		slog.Error("inventory reconcile: can't read this pod's name, disabled", "err", err)
		return
	}
	r := &reconciler{
		db:    db,
		lease: &lease{db: db, job: reconcileJob, identity: name, pods: newPodLookup()},
	}

	// The lease is renewed in its own loop so a long run doesn't let it lapse.
	r.held.Store(r.lease.tick(ctx))
	leaseDone := make(chan struct{})
	go func() {
		defer close(leaseDone)
		t := time.NewTicker(renewInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				r.held.Store(r.lease.tick(ctx))
			}
		}
	}()
	defer func() {
		<-leaseDone
		r.lease.release(context.WithoutCancel(ctx))
	}()

	for {
		if r.held.Load() {
			if err := r.run(ctx); err != nil && ctx.Err() == nil {
				reconcileRuns.WithLabelValues("error").Inc()
				slog.Warn("inventory reconcile failed", "err", err)
			}
		}
		wait := reconcileInterval
		if !r.held.Load() {
			wait = renewInterval // check again soon after a possible takeover
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (r *reconciler) run(ctx context.Context) error {
	start := time.Now()
	r.runs++

	var mb int
	if err := r.db.QueryRow(ctx, `SELECT reconcile_working_set_mb FROM demo_settings`).Scan(&mb); err != nil {
		return err
	}
	mb = min(max(mb, 1), maxWorkingSetMB)

	// Mark the run started; learn whether the previous one ever finished.
	var unfinished bool
	err := r.db.QueryRow(ctx, `
		UPDATE job_leases j SET run_started_at = now()
		FROM (SELECT run_started_at, run_finished_at FROM job_leases WHERE job = $1) prev
		WHERE j.job = $1 AND j.holder = $2
		RETURNING prev.run_started_at IS NOT NULL
		      AND (prev.run_finished_at IS NULL OR prev.run_finished_at < prev.run_started_at)`,
		reconcileJob, r.lease.identity).Scan(&unfinished)
	if err != nil {
		return err
	}
	// A restarted container that held the lease before picks up where the
	// interrupted run left off, loading the snapshot in one go.
	resume := r.runs == 1 && r.lease.resumed && unfinished
	slog.Info("inventory reconcile started", "resume", resume)

	snapshot, err := loadSnapshot(ctx, int64(mb)<<20, resume)
	if err != nil {
		return err
	}

	var products, negative, sold int64
	err = r.db.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE p.stock < 0),
		       coalesce(sum(s.sold), 0)
		FROM products p
		LEFT JOIN (
			SELECT oi.product_id, sum(oi.quantity) AS sold
			FROM order_items oi JOIN orders o ON o.id = oi.order_id
			WHERE o.created_at > now() - interval '24 hours'
			GROUP BY oi.product_id
		) s ON s.product_id = p.id`).Scan(&products, &negative, &sold)
	runtime.KeepAlive(snapshot) // held until the checks are done
	snapshot = nil
	debug.FreeOSMemory()
	if err != nil {
		return err
	}

	if _, err := r.db.Exec(ctx, `
		UPDATE job_leases SET run_finished_at = now() WHERE job = $1 AND holder = $2`,
		reconcileJob, r.lease.identity); err != nil {
		return err
	}
	reconcileRuns.WithLabelValues("success").Inc()
	reconcileLastSuccess.SetToCurrentTime()
	slog.Info("inventory reconcile finished",
		"products", products, "negative_stock", negative, "units_sold_24h", sold,
		"duration_ms", time.Since(start).Milliseconds())
	return nil
}

// loadSnapshot allocates size bytes, at reconcileLoadRate or within
// resumeLoadTime when resuming, touching every page so the memory is really
// committed. It stands in for reading the inventory snapshot.
func loadSnapshot(ctx context.Context, size int64, resume bool) ([][]byte, error) {
	rate := float64(reconcileLoadRate)
	if resume {
		rate = float64(size) / resumeLoadTime.Seconds()
	}
	var held [][]byte
	var loaded int64
	start := time.Now()
	t := time.NewTicker(loadTick)
	defer t.Stop()
	for loaded < size {
		target := min(size, int64(rate*time.Since(start).Seconds()))
		for ; loaded < target; loaded += snapshotChunk {
			chunk := make([]byte, snapshotChunk)
			for i := 0; i < len(chunk); i += memPageSize {
				chunk[i] = 1
			}
			held = append(held, chunk)
		}
		if loaded >= size {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	return held, nil
}
