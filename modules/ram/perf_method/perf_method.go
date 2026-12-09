// RAM measurement method based on perf_event_open hardware counters.
//
// It counts the CPU PMU events "mem-loads" and "mem-stores" and converts them
// to energy using the coefficients from ram.json.
//
// On hybrid Intel systems (cpu_core + cpu_atom PMUs) the counters are opened on
// the cores each PMU covers (see memcounters), so system-wide and per-process
// measurements account for both P-cores and E-cores.
package perfmethod

import (
	"fmt"
	"os"
	"time"

	"ecofloc/core"
	"ecofloc/modules/ram/memcounters"
	"ecofloc/modules/ram/ramfeatures"
)

func init() {
	core.RegisterMethod("ram", "metrics", PerfMethodCreator)
}

type perfMethod struct {
	cfg          core.Config
	features     ramfeatures.Features
	counters     *memcounters.CountersFds
	lastLoads    uint64
	lastStores   uint64
	lastReadTime time.Time
	totalEnergyJ float64
}

// PerfMethodCreator creates the RAM perf_event measurement method.
func PerfMethodCreator(cfg core.Config) (core.Method, error) {
	feat, ok := cfg.ModuleFeatures["ram"].(ramfeatures.Features)
	if !ok {
		return nil, fmt.Errorf("perf method: ram features not provided by the ram module")
	}
	return &perfMethod{
		cfg:      cfg,
		features: feat,
	}, nil
}

func (m *perfMethod) Start() error {
	var err error
	if m.cfg.PID == 0 {
		// System-wide: one load/store pair on each CPU
		m.counters, err = memcounters.OpenSystem()
	} else {
		// Per-process: one load/store pair per discovered PMU
		m.counters, err = memcounters.OpenPID(m.cfg.PID)
	}
	if err != nil {
		return fmt.Errorf("perf method: %w", err)
	}

	// Reset and enable all counters.
	if err := m.counters.Enable(); err != nil {
		_ = m.closeCounters()
		return fmt.Errorf("perf method: %w", err)
	}

	// Baseline reading so the first Measure() delta is correct.
	m.lastReadTime = time.Now()
	loads, stores, err := m.counters.Read()
	if err != nil {
		_ = m.Stop()
		return fmt.Errorf("perf method: baseline read: %w", err)
	}
	m.lastLoads = loads
	m.lastStores = stores
	return nil
}

func (m *perfMethod) Measure() ([]core.Sample, error) {
	if m.counters == nil {
		return nil, fmt.Errorf("perf method: counters not initialized")
	}

	now := time.Now()
	elapsed := now.Sub(m.lastReadTime).Seconds()
	if elapsed <= 0 {
		elapsed = m.cfg.SamplingCadence().Seconds()
	}
	// Read the counters
	loads, stores, err := m.counters.Read()
	if err != nil {
		return nil, fmt.Errorf("perf method: read: %w", err)
	}

	// Counters are cumulative, guard against resets.
	if loads < m.lastLoads {
		m.lastLoads = 0
	}
	if stores < m.lastStores {
		m.lastStores = 0
	}

	loadDelta := loads - m.lastLoads
	storeDelta := stores - m.lastStores

	// Calculate energy in Joules
	energyJ := (float64(loadDelta)*m.features.LoadEnergyNJ + float64(storeDelta)*m.features.StoreEnergyNJ) / 1e9
	powerW := 0.0
	if elapsed > 0 {
		powerW = energyJ / elapsed
	}

	m.totalEnergyJ += energyJ
	m.lastLoads = loads
	m.lastStores = stores
	m.lastReadTime = now

	return []core.Sample{{
		Module:    "ram",
		PID:       m.cfg.PID,
		Timestamp: now,
		Metrics: map[string]float64{
			"power_w":  powerW,
			"energy_j": energyJ,
		},
	}}, nil
}

func (m *perfMethod) Stop() error {
	if m.counters == nil {
		return nil
	}
	fmt.Fprintf(os.Stderr, "RAM: total measured energy: %.3f J\n", m.totalEnergyJ)
	return m.closeCounters()
}

// closeCounters closes the counters and marks the method as stopped
func (m *perfMethod) closeCounters() error {
	err := m.counters.Close()
	m.counters = nil
	return err
}
