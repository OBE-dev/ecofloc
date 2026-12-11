// Package intel implements the GPU measurement method for Intel GPUs (i915 and xe drivers).
// It produces power/energy samples from hardware energy counters:
//   - discrete GPUs: the hwmon energy counter exposed by the driver
//     under (/sys/class/drm/cardN/device/hwmon/hwmonX/energy1_input)
//   - integrated GPUs (PCI address 0000:00:02.0): the CPU RAPL GPU domain, read from
//     the perf event power/energy-gpu, or from the powercap "uncore" domain when the
//     perf event is not exposed
//
// Per-process energy is estimated from the process's GPU engine utilization reported
// by the driver in /proc/<pid>/fdinfo (DRM client usage stats).

package intel

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"ecofloc/core"

	"golang.org/x/sys/unix"
)

func init() {
	core.RegisterMethod("gpu", "intel", MethodCreator)
}

const (
	intelVendor     = "0x8086"
	integratedPCI   = "0000:00:02.0" // Intel integrated GPUs are always at this PCI address
	drmRoot         = "/sys/class/drm"
	powercapRoot    = "/sys/class/powercap"
	powerPMURoot    = "/sys/bus/event_source/devices/power"
	raplGPUDomain   = "uncore" // RAPL domain covering the integrated GPU
	perfGPUEventDir = "events/energy-gpu"
)

// intelMethod measures Intel GPU power/energy from hardware energy counters.
type intelMethod struct {
	cfg          core.Config
	gpus         []*gpuInfo
	lastMeasure  time.Time
	totalEnergyJ float64
}

// gpuInfo holds one Intel GPU, its energy counter and the per-process usage snapshot.
type gpuInfo struct {
	index      int    // DRM card number
	pciAddr    string // PCI address
	integrated bool   // true: integrated GPU ; false: discrete GPU
	source     energySource
	lastUsage  engineUsage // engine usage snapshot of the target PID
}

// energySource is an interface: any type with name(), delta() and close() counts as an energy source.
// we support here 3 possible sources (hwmon, perfRAPL, powercapRAPL)
type energySource interface {
	name() string
	delta() (float64, error)
	close() error
}

// MethodCreator creates a new Intel GPU measurement method instance.
func MethodCreator(cfg core.Config) (core.Method, error) {
	return &intelMethod{cfg: cfg}, nil
}

// Start enumerates the Intel GPUs and opens an energy counter for each of them.
func (m *intelMethod) Start() error {
	gpus, err := listGPUs()
	if err != nil {
		return fmt.Errorf("intel method: listing GPUs: %w", err)
	}
	// If no GPUs found, return error
	if len(gpus) == 0 {
		return fmt.Errorf("intel method: no Intel GPU found")
	}

	var errs []string
	for _, gpu := range gpus {
		src, err := openEnergySource(gpu)
		if err != nil {
			// skip the GPU but keep measuring the others
			errs = append(errs, fmt.Sprintf("card%d: %v", gpu.index, err))
			continue
		}
		gpu.source = src
		// if a PID is specified, read the initial engine usage
		if m.cfg.PID > 0 {
			gpu.lastUsage = readEngineUsage(m.cfg.PID, gpu.pciAddr)
		}
		m.gpus = append(m.gpus, gpu)
		fmt.Fprintf(os.Stderr, "GPU: intel method using %s for card%d\n", src.name(), gpu.index)
	}
	if len(m.gpus) == 0 {
		return fmt.Errorf("intel method: no readable GPU energy counter: %s", strings.Join(errs, "; "))
	}
	for _, e := range errs {
		fmt.Fprintf(os.Stderr, "GPU: intel method skipping %s\n", e)
	}

	// Initialize last measure time
	m.lastMeasure = time.Now()
	return nil
}

// Measure reads the energy consumed by each GPU since the last call and returns one sample per GPU.
// In per-process mode, the target PID's power consumption is estimated from
// its engine utilization: Pid_power = (Pid_engine_util / 100) * GPU_power
// The engine utilization is the percentage of time the GPU engine class
// was processing work for the target PID.
func (m *intelMethod) Measure() ([]core.Sample, error) {
	if len(m.gpus) == 0 {
		return nil, fmt.Errorf("intel method: not started")
	}

	now := time.Now()
	elapsed := now.Sub(m.lastMeasure).Seconds()
	if elapsed <= 0 {
		elapsed = m.cfg.SamplingCadence().Seconds()
	}
	m.lastMeasure = now

	var samples []core.Sample
	for _, gpu := range m.gpus {
		gpuEnergyJ, err := gpu.source.delta()
		if err != nil {
			return nil, fmt.Errorf("intel method: reading card%d: %w", gpu.index, err)
		}
		gpuPowerW := gpuEnergyJ / elapsed

		// In System-wide measurement: report the whole GPU power/energy.
		if m.cfg.PID == 0 {
			m.totalEnergyJ += gpuEnergyJ
			samples = append(samples, core.Sample{
				Module:    "gpu",
				PID:       0,
				Timestamp: now,
				Metrics: map[string]float64{
					"gpu_index":    float64(gpu.index),
					"gpu_power_w":  gpuPowerW,
					"gpu_energy_j": gpuEnergyJ,
				},
			})
			continue
		}

		// In Per-process measurement: estimate the consumption based on the engine utilization
		// of the PID on this GPU and the power consumption of that GPU
		cur := readEngineUsage(m.cfg.PID, gpu.pciAddr)
		engineUtil := cur.utilization(gpu.lastUsage, elapsed) * 100
		gpu.lastUsage = cur

		powerUtilW := gpuPowerW * (engineUtil / 100.0)
		energyUtilJ := powerUtilW * elapsed
		m.totalEnergyJ += energyUtilJ
		samples = append(samples, core.Sample{
			Module:    "gpu",
			PID:       m.cfg.PID,
			Timestamp: now,
			Metrics: map[string]float64{
				"gpu_index":          float64(gpu.index),
				"engine_utilization": engineUtil,
				"gpu_power_util_w":   powerUtilW,
				"gpu_energy_util_j":  energyUtilJ,
			},
		})
	}
	return samples, nil
}

// Stop prints the total measured energy and closes the energy counters.
func (m *intelMethod) Stop() error {
	if len(m.gpus) == 0 {
		return nil
	}
	fmt.Fprintf(os.Stderr, "GPU: total measured energy: %.3f J\n", m.totalEnergyJ)
	var firstErr error
	for _, gpu := range m.gpus {
		if err := gpu.source.close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	m.gpus = nil
	return firstErr
}

// listGPUs enumerates the Intel GPUs from the DRM cards in sysfs
// 0x8086 is Intel's PCI vendor ID, and every Intel GPU uses it
func listGPUs() ([]*gpuInfo, error) {
	// list /sys/class/drm/card<N>...
	cards, err := filepath.Glob(filepath.Join(drmRoot, "card[0-9]*"))
	if err != nil {
		return nil, err
	}
	var gpus []*gpuInfo
	for _, card := range cards {
		// keep only the last path element: "/sys/class/drm/card2" -> "card2"
		name := filepath.Base(card)
		// skip folder like (card0-HDMI-A-1) they are not GPUs
		if strings.Contains(name, "-") {
			continue
		}
		dev := filepath.Join(card, "device")
		// ignore any device which has a different vendor ID than intel vendor ID
		if readString(filepath.Join(dev, "vendor")) != intelVendor {
			continue
		}
		// only keep the card index: "card2" -> "2"
		index, err := strconv.Atoi(strings.TrimPrefix(name, "card"))
		if err != nil {
			continue
		}
		// resolve the "device" symlink to the real PCI device path:
		// ".../card2/device" -> "/sys/devices/pci0000:00/0000:00:02.0"
		devPath, err := filepath.EvalSymlinks(dev)
		if err != nil {
			continue
		}
		// the last path element is the PCI address: "0000:00:02.0"
		// we keep it to match the DRM clients
		pciAddr := filepath.Base(devPath)
		// the integrated GPU is always at 0000:00:02.0 on Intel platforms
		gpus = append(gpus, &gpuInfo{
			index:      index,
			pciAddr:    pciAddr,
			integrated: pciAddr == integratedPCI,
		})
	}
	return gpus, nil
}

// openEnergySource opens the energy counter of a GPU:
// discrete GPUs use the hwmon counter of the driver;
// integrated GPUs use the RAPL GPU domain (we try the perf event power/energy-gpu first, then the powercap "uncore" domain)
func openEnergySource(gpu *gpuInfo) (energySource, error) {
	// if discrete GPU
	if !gpu.integrated {
		return openHwmon(gpu.pciAddr)
	}
	// integrated GPU, we try first perf event, if not supported we try then powercap
	perfSrc, perfErr := openPerfRAPL()
	if perfErr == nil {
		return perfSrc, nil
	}
	powercapSrc, powercapErr := openPowercap()
	if powercapErr == nil {
		return powercapSrc, nil
	}
	return nil, fmt.Errorf("perf %v; powercap %v", perfErr, powercapErr)
}

// ---------------------------------------------------------------------------
// hwmon energy counter (discrete GPUs)
// ---------------------------------------------------------------------------

// hwmonSource reads the energy1_input file (microjoules).
type hwmonSource struct {
	path   string
	lastUJ uint64
}

func openHwmon(pciAddr string) (*hwmonSource, error) {
	paths, _ := filepath.Glob(filepath.Join("/sys/bus/pci/devices", pciAddr, "hwmon", "hwmon*", "energy1_input"))
	if len(paths) == 0 {
		return nil, fmt.Errorf("no hwmon energy counter")
	}
	s := &hwmonSource{path: paths[0]}
	var err error
	// read the initial energy value
	if s.lastUJ, err = readUint(s.path); err != nil {
		return nil, fmt.Errorf("reading %s: %w", s.path, err)
	}
	return s, nil
}

func (s *hwmonSource) name() string { return "hwmon " + s.path }

func (s *hwmonSource) delta() (float64, error) {
	energyUJ, err := readUint(s.path)
	if err != nil {
		return 0, err
	}
	var deltaUJ uint64
	if energyUJ >= s.lastUJ { // guard against counter resets (driver reload)
		deltaUJ = energyUJ - s.lastUJ
	}
	s.lastUJ = energyUJ
	return float64(deltaUJ) / 1e6, nil
}

func (s *hwmonSource) close() error { return nil }

// ---------------------------------------------------------------------------
// RAPL GPU domain through perf (integrated GPUs)
// ---------------------------------------------------------------------------

// perfRAPLSource reads the perf event power/energy-gpu.
type perfRAPLSource struct {
	fd        int
	scale     float64 // Joules per count, from energy-gpu.scale
	lastCount uint64
}

func openPerfRAPL() (*perfRAPLSource, error) {
	// PMU type: (/sys/bus/event_source/devices/power/type)
	pmuType, err := readUint(filepath.Join(powerPMURoot, "type"))
	if err != nil {
		return nil, fmt.Errorf("no RAPL power PMU: %w", err)
	}
	// event config: events/energy-gpu
	config, err := readEventConfig(filepath.Join(powerPMURoot, perfGPUEventDir))
	if err != nil {
		return nil, fmt.Errorf("energy-gpu event not exposed: %w", err)
	}
	// scale: Joules per count.
	// delta() function multiply the raw counter by it to get Joules
	scale, err := strconv.ParseFloat(readString(filepath.Join(powerPMURoot, perfGPUEventDir+".scale")), 64)
	if err != nil {
		return nil, fmt.Errorf("reading energy-gpu scale: %w", err)
	}
	// the cpumask lists one CPU per package
	cpuStr, _, _ := strings.Cut(readString(filepath.Join(powerPMURoot, "cpumask")), ",")
	cpu, err := strconv.Atoi(cpuStr)
	if err != nil {
		cpu = 0
	}

	// attr describe the event to count: which PMU (Type) and which event in it (Config)
	attr := &unix.PerfEventAttr{
		Type:   uint32(pmuType),
		Config: config,
		Size:   uint32(unsafe.Sizeof(unix.PerfEventAttr{})),
	}

	// open the perf event
	fd, err := unix.PerfEventOpen(attr, -1, cpu, -1, unix.PERF_FLAG_FD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("opening energy-gpu: %w", err)
	}
	s := &perfRAPLSource{fd: fd, scale: scale}
	// read the initial counter value: the reference for the first delta()
	if s.lastCount, err = readCounter(fd); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("reading energy-gpu: %w", err)
	}
	return s, nil
}

func (s *perfRAPLSource) name() string { return "perf power/energy-gpu" }

func (s *perfRAPLSource) delta() (float64, error) {
	count, err := readCounter(s.fd)
	if err != nil {
		return 0, err
	}
	var deltaCount uint64
	if count >= s.lastCount {
		deltaCount = count - s.lastCount
	}
	s.lastCount = count
	return float64(deltaCount) * s.scale, nil
}

func (s *perfRAPLSource) close() error { return unix.Close(s.fd) }

// ---------------------------------------------------------------------------
// RAPL GPU domain through powercap (integrated GPUs)
// ---------------------------------------------------------------------------

// powercapSource reads the energy_uj file (microjoules) of the RAPL "uncore" domain.
// The counter wraps around at max_energy_range_uj.
type powercapSource struct {
	path        string
	maxEnergyUJ uint64
	lastUJ      uint64
}

func openPowercap() (*powercapSource, error) {
	// the integrated GPU is on the first package (intel-rapl:0)
	entries, _ := filepath.Glob(filepath.Join(powercapRoot, "intel-rapl:0:*"))
	for _, e := range entries {
		// "name" holds the domain name: "core" (CPU cores), "uncore" (integrated GPU), "dram"...
		if readString(filepath.Join(e, "name")) != raplGPUDomain {
			continue
		}
		// energy_uj: cumulative energy of the domain in microjoules
		s := &powercapSource{path: filepath.Join(e, "energy_uj")}
		var err error
		// max_energy_range_uj: the value at which energy_uj wraps back to 0
		if s.maxEnergyUJ, err = readUint(filepath.Join(e, "max_energy_range_uj")); err != nil {
			return nil, fmt.Errorf("reading counter range: %w", err)
		}
		// read the initial energy value: the reference for the first delta()
		if s.lastUJ, err = readUint(s.path); err != nil {
			return nil, fmt.Errorf("reading %s (root required): %w", s.path, err)
		}
		return s, nil
	}
	return nil, fmt.Errorf("no RAPL %q domain under %s", raplGPUDomain, powercapRoot)
}

func (s *powercapSource) name() string { return "powercap " + s.path }

func (s *powercapSource) delta() (float64, error) {
	energyUJ, err := readUint(s.path)
	if err != nil {
		return 0, err
	}
	var deltaUJ uint64
	if energyUJ >= s.lastUJ {
		deltaUJ = energyUJ - s.lastUJ
	} else { // counter wrapped around
		deltaUJ = s.maxEnergyUJ - s.lastUJ + energyUJ
	}
	s.lastUJ = energyUJ
	return float64(deltaUJ) / 1e6, nil
}

func (s *powercapSource) close() error { return nil }

// ---------------------------------------------------------------------------
// Per-process engine usage (/proc/<pid>/fdinfo)
// ---------------------------------------------------------------------------

// engineUsage holds the cumulative engine usage of a process on one GPU, per engine class
// (render, copy, video, video-enhance, compute). Two formats exist:
//   - i915: drm-engine-<class>: <busy time> ns
//   - xe:   drm-cycles-<class>: <busy cycles> and drm-total-cycles-<class>: <GPU cycles>
//
// drm-engine-capacity-<class> gives the number of engines of the class (1 when missing).
type engineUsage struct {
	busyNs      map[string]uint64
	cycles      map[string]uint64
	totalCycles map[string]uint64
	capacity    map[string]uint64
}

// readEngineUsage sums the engine usage of all DRM clients of the PID on the GPU at pciAddr.
// A process that is not using the GPU has an empty usage.
func readEngineUsage(pid int, pciAddr string) engineUsage {
	u := engineUsage{
		busyNs:      make(map[string]uint64),
		cycles:      make(map[string]uint64),
		totalCycles: make(map[string]uint64),
		capacity:    make(map[string]uint64),
	}
	fdinfos, _ := filepath.Glob(fmt.Sprintf("/proc/%d/fdinfo/*", pid))
	// several file descriptors can refer to the same DRM client: count each client once
	seenClients := make(map[string]bool)
	for _, path := range fdinfos {
		fields := readFdinfo(path)
		driver := fields["drm-driver"]
		// the supported drivers by Intel GPU are: i915 and xe
		if driver != "i915" && driver != "xe" {
			continue
		}
		// drm-pdev should match the pci Address of the GPU
		if fields["drm-pdev"] != pciAddr {
			continue
		}
		// several fds in the same process can point to the same DRM client
		// we ignore the DRM client we already worked
		clientID := fields["drm-client-id"]
		if seenClients[clientID] {
			continue
		}
		seenClients[clientID] = true

		for key, val := range fields {
			switch {
			case strings.HasPrefix(key, "drm-engine-capacity-"):
				u.capacity[strings.TrimPrefix(key, "drm-engine-capacity-")] = parseFirstUint(val)
			case strings.HasPrefix(key, "drm-engine-"):
				u.busyNs[strings.TrimPrefix(key, "drm-engine-")] += parseFirstUint(val)
			case strings.HasPrefix(key, "drm-total-cycles-"):
				u.totalCycles[strings.TrimPrefix(key, "drm-total-cycles-")] = parseFirstUint(val)
			case strings.HasPrefix(key, "drm-cycles-"):
				u.cycles[strings.TrimPrefix(key, "drm-cycles-")] += parseFirstUint(val)
			}
		}
	}
	return u
}

// utilization returns the utilization (0..1) of the busiest engine class between prev and u.
// The engine classes (render, copy, video...) run in parallel: the process's share of the
// GPU is taken as the utilization of its busiest class, not the sum of all classes.
func (u engineUsage) utilization(prev engineUsage, elapsed float64) float64 {
	best := 0.0

	// i915: drm-engine-<class> is the busy time in nanoseconds.
	// utilization = busy time during the interval / (interval length * number of engines of the class(engine capacity))
	for class, busy := range u.busyNs {
		// a lower value than before means the counter restarted: skip it
		if busy < prev.busyNs[class] || elapsed <= 0 {
			continue
		}
		// busy delta (ns) / (elapsed s * 1e9 ns/s * capacity).
		// drm-engine-<class> is the busy time summed over all the engines of the class.
		// The video class has 2 engines (drm-engine-capacity-video: 2): if both work during
		// a whole 1 s interval, the counter grows by 2 s (1 s per engine).
		// Dividing by the number of engines keeps the result in 0..1 (2 s / (1 s * 2) = 1 = 100%)
		util := float64(busy-prev.busyNs[class]) / (elapsed * 1e9 * float64(u.engineCapacity(class)))
		// keep the busiest class
		best = max(best, util)
	}

	// xe: drm-cycles-<class> is the number of GPU cycles the engines worked for the process,
	// drm-total-cycles-<class> the GPU's cycle counter (the clock, busy or not).
	// utilization = busy cycles during the interval / (GPU cycles during the interval * number of engines)
	// It does not need the wall time: both counters come from the same GPU clock
	for class, cycles := range u.cycles {
		total, prevTotal := u.totalCycles[class], prev.totalCycles[class]
		// a lower value than before means the counter restarted: skip it
		if cycles < prev.cycles[class] || total <= prevTotal || prevTotal == 0 {
			continue
		}
		util := float64(cycles-prev.cycles[class]) / (float64(total-prevTotal) * float64(u.engineCapacity(class)))
		// keep the busiest class
		best = max(best, util)
	}

	// clamp to 1 (100%)
	return min(best, 1)
}

// engineCapacity returns the number of engines of a class (1 when not reported).
func (u engineUsage) engineCapacity(class string) uint64 {
	if c := u.capacity[class]; c > 0 {
		return c
	}
	return 1
}

// readFdinfo parses the "key: value" lines of a /proc/<pid>/fdinfo/<fd> file.
func readFdinfo(path string) map[string]string {
	fields := make(map[string]string)
	f, err := os.Open(path)
	if err != nil {
		return fields
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		key, val, ok := strings.Cut(scanner.Text(), ":")
		if !ok {
			continue
		}
		fields[strings.TrimSpace(key)] = strings.TrimSpace(val)
	}
	return fields
}

// parseFirstUint parses the first field of a value such as "12345 ns" (0 on error).
func parseFirstUint(val string) uint64 {
	first, _, _ := strings.Cut(val, " ")
	n, _ := strconv.ParseUint(first, 10, 64)
	return n
}

// readString reads a sysfs file and returns its trimmed content ("" on error).
func readString(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.Trim(strings.TrimSpace(string(data)), "\x00")
}

// readUint reads a single unsigned integer from a sysfs file.
func readUint(path string) (uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
}

// readEventConfig reads a perf event file such as "event=0x04" and returns the config value.
func readEventConfig(path string) (uint64, error) {
	s := readString(path)
	if s == "" {
		return 0, fmt.Errorf("%s not found", path)
	}
	for _, f := range strings.Split(s, ",") {
		key, val, ok := strings.Cut(strings.TrimSpace(f), "=")
		if ok && key == "event" {
			return strconv.ParseUint(val, 0, 64)
		}
	}
	return 0, fmt.Errorf("no event in %q", s)
}

// readCounter reads the current value from a perf event file descriptor
// and returns the value as a uint64
func readCounter(fd int) (uint64, error) {
	var buf [8]byte
	n, err := unix.Read(fd, buf[:])
	if err != nil {
		return 0, err
	}
	if n != 8 {
		return 0, fmt.Errorf("unexpected read size %d", n)
	}
	return binary.LittleEndian.Uint64(buf[:]), nil
}
