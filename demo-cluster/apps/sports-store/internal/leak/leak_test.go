package leak

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func newTestLeaker(fast bool) *leaker {
	return &leaker{
		limit:        1 << 40, // large, so a test never allocates toward it
		fastRestart:  fast,
		enabledGauge: prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_active"}),
		bytesGauge:   prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_held_bytes"}),
	}
}

func TestApplyRamp(t *testing.T) {
	cases := []struct {
		name  string
		fast  bool
		reads []bool // successive values of the enabled flag
		want  time.Duration
	}{
		{"restart, fast", true, []bool{true}, restartRamp},
		{"restart, not fast", false, []bool{true}, 30 * time.Second},
		{"turned on while running, fast", true, []bool{false, true}, 30 * time.Second},
		{"turned off and on again, fast", true, []bool{true, false, true}, 30 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := newTestLeaker(c.fast)
			for _, on := range c.reads {
				l.apply(on, 30)
			}
			if !l.enabled {
				t.Fatal("leak not running after the last read enabled it")
			}
			if l.ramp != c.want {
				t.Errorf("ramp = %v, want %v", l.ramp, c.want)
			}
		})
	}
}

func TestApplyKeepsFastRampUntilSecondsChange(t *testing.T) {
	l := newTestLeaker(true)
	l.apply(true, 30)
	l.apply(true, 30) // a later poll with the same setting keeps the run
	if l.ramp != restartRamp {
		t.Errorf("ramp = %v after a repeat read, want %v", l.ramp, restartRamp)
	}
	l.apply(true, 60) // new seconds re-time the run at the normal pace
	if l.ramp != 60*time.Second {
		t.Errorf("ramp = %v after seconds changed, want 60s", l.ramp)
	}
}
