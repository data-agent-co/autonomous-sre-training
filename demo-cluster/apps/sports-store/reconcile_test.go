package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadSnapshotSizeAndRate(t *testing.T) {
	const size = 4 << 20
	start := time.Now()
	held, err := loadSnapshot(context.Background(), size, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(held) * snapshotChunk; got != size {
		t.Fatalf("loaded %d bytes, want %d", got, size)
	}
	// 4 MiB at 8 MiB/s: about half a second, not all at once.
	if d := time.Since(start); d < 300*time.Millisecond {
		t.Fatalf("normal load took %v, want it paced at reconcileLoadRate", d)
	}

	start = time.Now()
	if _, err := loadSnapshot(context.Background(), 64<<20, true); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > resumeLoadTime+time.Second {
		t.Fatalf("resumed load took %v, want about %v", d, resumeLoadTime)
	}
}

func TestLoadSnapshotStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := loadSnapshot(ctx, 1<<30, false); err == nil {
		t.Fatal("want an error once the context ends")
	}
}

func TestPodLookupAlive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/pods/running":
			w.Write([]byte(`{"metadata":{"name":"running"}}`))
		case "/pods/terminating":
			w.Write([]byte(`{"metadata":{"name":"terminating","deletionTimestamp":"2026-12-13T10:00:00Z"}}`))
		case "/pods/broken":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &podLookup{client: srv.Client(), base: srv.URL + "/pods/", tokenFile: tokenFile}

	for _, tc := range []struct {
		pod     string
		alive   bool
		wantErr bool
	}{
		{"running", true, false},
		{"terminating", false, false},
		{"gone", false, false},
		{"broken", false, true},
	} {
		alive, err := p.alive(context.Background(), tc.pod)
		if (err != nil) != tc.wantErr || alive != tc.alive {
			t.Errorf("%s: alive=%v err=%v, want alive=%v err=%v", tc.pod, alive, err, tc.alive, tc.wantErr)
		}
	}
}

func TestHolderGoneFallsBackToStaleTTL(t *testing.T) {
	l := &lease{} // no Kubernetes API
	if l.holderGone(context.Background(), "p", leaseTTL+time.Second) {
		t.Error("holder replaced after leaseTTL with no way to check its pod; want it kept until staleTTL")
	}
	if !l.holderGone(context.Background(), "p", staleTTL) {
		t.Error("holder kept past staleTTL")
	}
}
