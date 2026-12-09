// RAM measurement method based on the Intel RAPL "dram" energy counter exposed by the Linux powercap framework
// (/sys/class/powercap/intel-rapl:*). It reports the energy actually measured
// by the hardware.
//
// For per-PID monitoring the measured energy is attributed to the PID proportionally to its
// share of the memory accesses (mem-loads/mem-stores perf counters, see memcounters).
// The loads and stores are weighted by the same ram.json coefficients as the perf method,
// because a store does not cost the same energy as a load.
package rapl

import (
	"ecofloc/core"
	"ecofloc/modules/ram/memcounters"
	"ecofloc/modules/ram/ramfeatures"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func init() {
	core.RegisterMethod("ram", "rapl", RAPLMethodCreator)
}

const powercapRoot = "/sys/class/powercap"

// RAPL domain for RAM consumption. There is one per CPU socket (intel-rapl:<socket>:<n>).
const raplDomain = "dram"

// dramDomain is the energy counter of one socket's dram domain.
type dramDomain struct {
	energyPath   string
	maxEnergyUJ  uint64
	lastEnergyUJ uint64
}

type raplMethod struct {
	cfg          core.Config
	domains      []*dramDomain // one per socket, their energy is summed
	lastReadTime time.Time
	totalEnergyJ float64

	// per-PID monitoring only
	features   ramfeatures.Features     // load/store energy coefficients, used to weight the accesses
	sysCounter *memcounters.CountersFds // memory accesses of the whole system
	pidCounter *memcounters.CountersFds // memory accesses of the target PID
	lastSys    float64                  // weighted accesses snapshot of the whole system
	lastPID    float64                  // weighted accesses snapshot of the target PID
}

func RAPLMethodCreator(cfg core.Config) (core.Method, error) {
	feat, ok := cfg.ModuleFeatures["ram"].(ramfeatures.Features)
	if !ok {
		return nil, fmt.Errorf("rapl method: ram features not provided by the ram module")
	}
	return &raplMethod{cfg: cfg, features: feat}, nil
}

func (m *raplMethod) Start() error {
	dirs, err := findDomains()
	if err != nil {
		return fmt.Errorf("rapl method: %w", err)
	}
	domains := make([]*dramDomain, 0, len(dirs))
	for _, dir := range dirs {
		d := &dramDomain{energyPath: filepath.Join(dir, "energy_uj")}
		d.maxEnergyUJ, err = readUint(filepath.Join(dir, "max_energy_range_uj"))
		if err != nil {
			return fmt.Errorf("rapl method: reading counter range: %w", err)
		}
		// read the initial energy value
		d.lastEnergyUJ, err = readUint(d.energyPath)
		if err != nil {
			return fmt.Errorf("rapl method: reading %s: %w", d.energyPath, err)
		}
		domains = append(domains, d)
	}
	m.domains = domains
	// if a PID is specified, open the memory access counters and read their initial values
	if m.cfg.PID > 0 {
		if err := m.openCounters(); err != nil {
			m.closeCounters()
			m.domains = nil
			return fmt.Errorf("rapl method: %w", err)
		}
	}
	m.lastReadTime = time.Now()
	fmt.Fprintf(os.Stderr, "RAM: rapl method using %d %q domain(s)\n", len(m.domains), raplDomain)
	return nil
}

func (m *raplMethod) Measure() ([]core.Sample, error) {
	if len(m.domains) == 0 {
		return nil, fmt.Errorf("rapl method: not started")
	}

	now := time.Now()
	elapsed := now.Sub(m.lastReadTime).Seconds()
	if elapsed <= 0 {
		elapsed = m.cfg.SamplingCadence().Seconds()
	}
	// read the current energy value (in microjoules) of every socket.
	// All values are read before any is stored, so a failed read leaves the snapshots consistent.
	current := make([]uint64, len(m.domains))
	for i, d := range m.domains {
		energyUJ, err := readUint(d.energyPath)
		if err != nil {
			return nil, fmt.Errorf("rapl method: read: %w", err)
		}
		current[i] = energyUJ
	}
	var deltaUJ uint64
	for i, d := range m.domains {
		// the counter wraps around at max_energy_range_uj
		if current[i] >= d.lastEnergyUJ {
			deltaUJ += current[i] - d.lastEnergyUJ
		} else { // counter wrapped around
			deltaUJ += d.maxEnergyUJ - d.lastEnergyUJ + current[i]
		}
	}
	energyJ := float64(deltaUJ) / 1e6

	pid := 0
	if m.cfg.PID > 0 {
		// RAPL is a system-wide measurement. To get the energy consumption for a specific PID,
		// we attribute the energy to the PID proportionally to its share of the memory accesses
		// (loads and stores weighted by their energy coefficients) during the interval.
		pid = m.cfg.PID
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); err != nil {
			return nil, nil // the process has exited
		}
		sys, err := m.weightedAccesses(m.sysCounter)
		if err != nil {
			return nil, fmt.Errorf("rapl method: reading system counters: %w", err)
		}
		cur, err := m.weightedAccesses(m.pidCounter)
		if err != nil {
			return nil, fmt.Errorf("rapl method: reading pid counters: %w", err)
		}
		var pidDelta, sysDelta float64
		if cur >= m.lastPID { // guard against counter resets
			pidDelta = cur - m.lastPID
		}
		if sys >= m.lastSys {
			sysDelta = sys - m.lastSys
		}
		m.lastPID, m.lastSys = cur, sys
		if sysDelta > 0 {
			energyJ *= min(pidDelta/sysDelta, 1)
		} else {
			energyJ = 0
		}
	}

	for i, d := range m.domains {
		d.lastEnergyUJ = current[i]
	}
	m.lastReadTime = now
	m.totalEnergyJ += energyJ

	return []core.Sample{{
		Module:    "ram",
		PID:       pid,
		Timestamp: now,
		Metrics: map[string]float64{
			"power_w":  energyJ / elapsed,
			"energy_j": energyJ,
		},
	}}, nil
}

func (m *raplMethod) Stop() error {
	if len(m.domains) == 0 {
		return nil
	}
	fmt.Fprintf(os.Stderr, "RAM: total measured energy: %.3f J (rapl %s)\n", m.totalEnergyJ, raplDomain)
	m.domains = nil
	m.closeCounters()
	return nil
}

// openCounters opens the system-wide and per-PID memory access counters,
// enables them and reads their initial weighted values.
func (m *raplMethod) openCounters() error {
	var err error
	if m.sysCounter, err = memcounters.OpenSystem(); err != nil {
		return fmt.Errorf("system counters: %w", err)
	}
	if m.pidCounter, err = memcounters.OpenPID(m.cfg.PID); err != nil {
		return fmt.Errorf("pid counters: %w", err)
	}
	if err = m.sysCounter.Enable(); err != nil {
		return fmt.Errorf("system counters: %w", err)
	}
	if err = m.pidCounter.Enable(); err != nil {
		return fmt.Errorf("pid counters: %w", err)
	}
	if m.lastSys, err = m.weightedAccesses(m.sysCounter); err != nil {
		return fmt.Errorf("system counters baseline read: %w", err)
	}
	if m.lastPID, err = m.weightedAccesses(m.pidCounter); err != nil {
		return fmt.Errorf("pid counters baseline read: %w", err)
	}
	return nil
}

// closeCounters closes the memory access counters, if they are open.
func (m *raplMethod) closeCounters() {
	if m.sysCounter != nil {
		_ = m.sysCounter.Close()
		m.sysCounter = nil
	}
	if m.pidCounter != nil {
		_ = m.pidCounter.Close()
		m.pidCounter = nil
	}
}

// weightedAccesses reads the loads and stores of the counters and weights them by their
// energy coefficients, because a store does not cost the same energy as a load.
// Only the ratio between the PID and the system is used, so the unit does not matter.
func (m *raplMethod) weightedAccesses(c *memcounters.CountersFds) (float64, error) {
	loads, stores, err := c.Read()
	if err != nil {
		return 0, err
	}
	return float64(loads)*m.features.LoadEnergyNJ + float64(stores)*m.features.StoreEnergyNJ, nil
}

// findDomains returns the directories of all dram RAPL domains under the powercap root,
// one per CPU socket.
func findDomains() ([]string, error) {
	entries, err := filepath.Glob(filepath.Join(powercapRoot, "intel-rapl:*"))
	if err != nil || len(entries) == 0 {
		return nil, fmt.Errorf("no intel-rapl domain found under %s", powercapRoot)
	}
	var dirs []string
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(e, "name"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(data)) == raplDomain {
			dirs = append(dirs, e)
		}
	}
	if len(dirs) == 0 {
		return nil, fmt.Errorf("RAPL domain %q not found", raplDomain)
	}
	return dirs, nil
}

// readUint reads a single unsigned integer from a sysfs/procfs file.
func readUint(path string) (uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
}
