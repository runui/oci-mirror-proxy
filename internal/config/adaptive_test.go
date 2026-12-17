package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAdaptiveDropInAndRollback(t *testing.T) {
	main := filepath.Join(t.TempDir(), "config.yaml")
	writeDocument(t, main, `registries:
  docker.io:
    adaptive: {window: 12s, prefer_fast_upstreams: true}
`)
	fragment := filepath.Join(DropInDir(main), "adaptive.yaml")
	writeDocument(t, fragment, `registries:
  docker.io:
    adaptive:
      max_parallel: 2
      reprobe_interval: 45s
      stall_timeout: 4s
      prefer_fast_upstreams: false
`)
	load := func() Adaptive {
		t.Helper()
		cfg, err := Load(main)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Registries["docker.io"].Adaptive
	}
	if a := load(); a.MaxParallel != 2 || a.ReprobeInterval != 45*time.Second || a.StallTimeout != 4*time.Second || a.PreferFastUpstreams || a.Window != 12*time.Second {
		t.Fatalf("merged settings: %+v", a)
	}
	if err := os.Remove(fragment); err != nil {
		t.Fatal(err)
	}
	if a := load(); a.MaxParallel != 1 || a.ReprobeInterval != 0 || a.StallTimeout != 0 || !a.PreferFastUpstreams || a.Window != 12*time.Second {
		t.Fatalf("rollback: %+v", a)
	}
}

func TestAdaptiveDefaultsAndValidation(t *testing.T) {
	c := Default()
	r := c.Registries["docker.io"]
	if !r.Adaptive.Enabled || r.Adaptive.Window != 10*time.Second || r.Adaptive.ProbeTimeout != 5*time.Second || r.Adaptive.MinBytesPerSecond != 262144 || r.Adaptive.MaxSwitches != 3 {
		t.Fatalf("defaults=%+v", r.Adaptive)
	}
	if a := r.Adaptive; a.MaxParallel != 1 || a.StallTimeout != 0 || a.ReprobeInterval != 0 || a.PreferFastUpstreams {
		t.Fatalf("unexpected adaptive defaults %+v", a)
	}
	r.Adaptive.MaxParallel = 2
	r.Adaptive.ReprobeInterval = 30 * time.Second
	r.Adaptive.StallTimeout = 5 * time.Second
	r.Adaptive.PreferFastUpstreams = true
	c.Registries["docker.io"] = r
	encoded, err := Encode(c)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(encoded)
	if err != nil || decoded.Registries["docker.io"].Adaptive != r.Adaptive {
		t.Fatalf("roundtrip: %v", err)
	}
	for _, field := range []string{"window", "timeout", "speed", "switches", "parallel", "reprobe", "stall"} {
		t.Run(field, func(t *testing.T) {
			bad := r
			switch field {
			case "window":
				bad.Adaptive.Window = -1
			case "timeout":
				bad.Adaptive.ProbeTimeout = -1
			case "speed":
				bad.Adaptive.MinBytesPerSecond = -1
			case "switches":
				bad.Adaptive.MaxSwitches = -1
			case "parallel":
				bad.Adaptive.MaxParallel = -1
			case "reprobe":
				bad.Adaptive.ReprobeInterval = -1
			case "stall":
				bad.Adaptive.StallTimeout = -1
			}
			cfg := c.Clone()
			cfg.Registries["docker.io"] = bad
			if cfg.Validate() == nil {
				t.Fatal("negative adaptive setting accepted")
			}
		})
	}
}
