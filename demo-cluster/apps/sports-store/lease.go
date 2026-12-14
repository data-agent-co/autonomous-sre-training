package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// lease elects one web app pod to run a background job, using a row in the
// job_leases table. The holder renews it every renewInterval. Another pod
// takes it over only once the lease has gone unrenewed for leaseTTL and the
// holder's pod is gone or shutting down (asked of the Kubernetes API), or,
// if the API can't say, once the lease has gone unrenewed for staleTTL.
//
// Checking the pod, not just the renewal time, keeps the lease on a pod
// whose container is restarting: in CrashLoopBackOff the container can be
// down for up to 5 minutes between runs, and it renews the lease again as
// soon as it starts (its hostname, the pod name, is unchanged). Deleting
// the pod, or a rollout, hands the lease to another pod within about
// leaseTTL. A pod that shuts down cleanly releases the lease at once.
type lease struct {
	db       *pgxpool.Pool
	job      string
	identity string     // this pod's name
	pods     *podLookup // nil outside Kubernetes

	held bool
	// resumed: the first acquisition in this process found the lease
	// already ours, so this container is a restart of the previous holder.
	resumed  bool
	acquired bool // acquired at least once in this process
}

const (
	renewInterval = 10 * time.Second
	leaseTTL      = 30 * time.Second
	staleTTL      = 10 * time.Minute // longer than the kubelet's 5-minute maximum restart back-off
)

// tick renews or tries to take the lease, and reports whether this pod
// holds it.
func (l *lease) tick(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	held, err := l.try(ctx)
	if err != nil {
		// Keep the current state through a database blip; a holder that
		// can't renew loses the lease to the TTL like any other.
		if ctx.Err() == nil {
			slog.Warn("job lease: renew failed", "job", l.job, "err", err)
		}
		return l.held
	}
	if held != l.held {
		if held {
			slog.Info("job lease acquired", "job", l.job, "holder", l.identity)
		} else {
			slog.Info("job lease lost", "job", l.job, "holder", l.identity)
		}
	}
	l.held = held
	return held
}

func (l *lease) try(ctx context.Context) (bool, error) {
	tag, err := l.db.Exec(ctx, `
		INSERT INTO job_leases (job, holder, renewed_at) VALUES ($1, $2, now())
		ON CONFLICT (job) DO NOTHING`, l.job, l.identity)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 1 { // first pod ever to run the job
		l.acquired = true
		return true, nil
	}
	var holder string
	var renewed time.Time
	var age time.Duration
	err = l.db.QueryRow(ctx, `
		SELECT holder, renewed_at, now() - renewed_at FROM job_leases WHERE job = $1`, l.job).
		Scan(&holder, &renewed, &age)
	if err != nil {
		return false, err
	}

	if holder == l.identity {
		tag, err := l.db.Exec(ctx, `
			UPDATE job_leases SET renewed_at = now() WHERE job = $1 AND holder = $2`, l.job, l.identity)
		if err != nil {
			return false, err
		}
		ok := tag.RowsAffected() == 1
		if ok && !l.acquired {
			l.acquired, l.resumed = true, true
		}
		return ok, nil
	}

	if age < leaseTTL || !l.holderGone(ctx, holder, age) {
		return false, nil
	}
	// Take it over only if nobody else did since we read it.
	tag, err = l.db.Exec(ctx, `
		UPDATE job_leases SET holder = $2, renewed_at = now()
		WHERE job = $1 AND holder = $3 AND renewed_at = $4`, l.job, l.identity, holder, renewed)
	if err != nil {
		return false, err
	}
	ok := tag.RowsAffected() == 1
	if ok {
		slog.Info("job lease taken over", "job", l.job, "from", holder)
		l.acquired = true
	}
	return ok, nil
}

// holderGone reports whether the lease's holder can be replaced: its pod no
// longer exists or is shutting down, or nobody can tell and the lease is
// older than staleTTL.
func (l *lease) holderGone(ctx context.Context, holder string, age time.Duration) bool {
	if l.pods != nil {
		alive, err := l.pods.alive(ctx, holder)
		if err == nil {
			return !alive
		}
		slog.Debug("job lease: can't look up holder pod", "pod", holder, "err", err)
	}
	return age >= staleTTL
}

// release gives the lease up so another pod can take it at once (called on
// a clean shutdown).
func (l *lease) release(ctx context.Context) {
	if !l.held {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := l.db.Exec(ctx, `
		UPDATE job_leases SET renewed_at = 'epoch' WHERE job = $1 AND holder = $2`, l.job, l.identity); err != nil {
		slog.Warn("job lease: release failed", "job", l.job, "err", err)
		return
	}
	l.held = false
}

// podLookup reads pods in this pod's namespace from the Kubernetes API with
// the pod's service account (it needs get on pods).
type podLookup struct {
	client    *http.Client
	base      string // https://host:port/api/v1/namespaces/<ns>/pods/
	tokenFile string
}

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// newPodLookup returns nil when not running in a Kubernetes pod.
func newPodLookup() *podLookup {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil
	}
	ns := os.Getenv("POD_NAMESPACE")
	if ns == "" {
		b, err := os.ReadFile(saDir + "/namespace")
		if err != nil {
			return nil
		}
		ns = strings.TrimSpace(string(b))
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil
	}
	if strings.Contains(host, ":") { // IPv6
		host = "[" + host + "]"
	}
	return &podLookup{
		client: &http.Client{
			Timeout:   3 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
		},
		base:      fmt.Sprintf("https://%s:%s/api/v1/namespaces/%s/pods/", host, port, url.PathEscape(ns)),
		tokenFile: saDir + "/token",
	}
}

var errUnknown = errors.New("pod status unknown")

// alive reports whether the named pod exists and is not being deleted.
func (p *podLookup) alive(ctx context.Context, name string) (bool, error) {
	token, err := os.ReadFile(p.tokenFile) // re-read: the kubelet rotates it
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.base+url.PathEscape(name), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var pod struct {
			Metadata struct {
				DeletionTimestamp *time.Time `json:"deletionTimestamp"`
			} `json:"metadata"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&pod); err != nil {
			return false, err
		}
		return pod.Metadata.DeletionTimestamp == nil, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("%w: HTTP %d", errUnknown, resp.StatusCode)
	}
}

// podName is this pod's name: POD_NAME (downward API) or the hostname.
func podName() (string, error) {
	if n := os.Getenv("POD_NAME"); n != "" {
		return n, nil
	}
	return os.Hostname()
}
