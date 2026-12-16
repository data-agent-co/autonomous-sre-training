package pgconf

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestApplyLifetime(t *testing.T) {
	base, err := pgxpool.ParseConfig("host=localhost")
	if err != nil {
		t.Fatal(err)
	}
	defLifetime, defHealth := base.MaxConnLifetime, base.HealthCheckPeriod

	cases := []struct {
		raw                      string
		wantLifetime, wantHealth time.Duration
		wantErr                  bool
	}{
		{raw: "", wantLifetime: defLifetime, wantHealth: defHealth},
		{raw: "0", wantLifetime: defLifetime, wantHealth: defHealth},
		{raw: "1m", wantLifetime: time.Minute, wantHealth: 15 * time.Second},
		{raw: "10m", wantLifetime: 10 * time.Minute, wantHealth: time.Minute},
		{raw: "soon", wantErr: true},
		{raw: "-1m", wantErr: true},
	}
	for _, c := range cases {
		cfg := base.Copy()
		err := applyLifetime(cfg, c.raw)
		if c.wantErr {
			if err == nil {
				t.Errorf("%q: want an error", c.raw)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.raw, err)
			continue
		}
		if cfg.MaxConnLifetime != c.wantLifetime || cfg.HealthCheckPeriod != c.wantHealth {
			t.Errorf("%q: lifetime %v, health check %v; want %v, %v",
				c.raw, cfg.MaxConnLifetime, cfg.HealthCheckPeriod, c.wantLifetime, c.wantHealth)
		}
	}
}
