// Package memcounters opens and reads the CPU PMU events "mem-loads" and
// "mem-stores" through perf_event_open. It is shared by the RAM measurement
// methods (metrics and RAPL) that need memory access counts (perf method, rapl method).
//
// On hybrid Intel systems (cpu_core + cpu_atom PMUs) it discovers both PMUs and
// opens the events on the cores each PMU covers, so system-wide and per-process
// counts account for both P-cores and E-cores.
package memcounters

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// CountersFds holds the open mem-loads/mem-stores file descriptors of one scope
// (the whole system or one process).
type CountersFds struct {
	loadFds  []int
	storeFds []int
}

// pmuInfo describes a CPU PMU
type pmuInfo struct {
	name    string
	pmuType uint32
	load    uint64
	store   uint64
}

// OpenSystem opens one load/store perfEvents on each CPU, using the PMU that
// actually covers that CPU, to count the events of all processes.
func OpenSystem() (*CountersFds, error) {
	// Discover available PMUs (cpu_core, cpu_atom, etc.)
	pmus, err := discoverPMUs()
	if err != nil {
		return nil, err
	}

	c := &CountersFds{}
	ncpus := runtime.NumCPU()
	// Iterate over each CPU
	for cpu := 0; cpu < ncpus; cpu++ {
		opened := false
		var errs []string
		// Try each PMU until one succeeds, because not all PMUs are available on all CPUs
		for _, pmu := range pmus {
			// use -1 for PID to specify that we want to monitor all PIDs on this CPU
			lfd, lerr := openPerfEvent(pmu.pmuType, pmu.load, -1, int32(cpu), false)
			if lerr != nil {
				errs = append(errs, fmt.Sprintf("%s/mem-loads: %v", pmu.name, lerr))
				continue
			}
			sfd, serr := openPerfEvent(pmu.pmuType, pmu.store, -1, int32(cpu), false)
			if serr != nil {
				_ = unix.Close(lfd)
				errs = append(errs, fmt.Sprintf("%s/mem-stores: %v", pmu.name, serr))
				continue
			}
			c.loadFds = append(c.loadFds, lfd)
			c.storeFds = append(c.storeFds, sfd)
			opened = true
			break
		}
		// If no PMU succeeded for this CPU, close all opened FDs and return an error
		if !opened {
			_ = c.Close()
			return nil, fmt.Errorf("could not open mem-loads/mem-stores on CPU %d: %s", cpu, strings.Join(errs, "; "))
		}
	}
	return c, nil
}

// OpenPID opens one load/store perfEvents per discovered PMU for every thread of the
// given process. perf_event_open follows a single thread, so each thread needs its own
// counters. The kernel counts events that occur while the thread runs on cores
// covered by each PMU.
// The counters are opened with the inherit bit, so threads and child processes created
// after OpenPID are counted too, through the counters of the thread that created them.
func OpenPID(pid int) (*CountersFds, error) {
	// Discover available PMUs (cpu_core, cpu_atom, etc.)
	pmus, err := discoverPMUs()
	if err != nil {
		return nil, err
	}
	// List the threads of the process
	tasks, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil {
		return nil, fmt.Errorf("listing threads of pid %d: %w", pid, err)
	}

	c := &CountersFds{}
	var errs []string
	for _, task := range tasks {
		tid, err := strconv.Atoi(task.Name())
		if err != nil {
			continue
		}
		for _, pmu := range pmus {
			// use -1 for CPU to specify that we want to monitor this thread on all CPUs
			lfd, err := openPerfEvent(pmu.pmuType, pmu.load, int32(tid), -1, true)
			if err != nil {
				errs = append(errs, fmt.Sprintf("tid %d %s/mem-loads: %v", tid, pmu.name, err))
				continue
			}
			sfd, err := openPerfEvent(pmu.pmuType, pmu.store, int32(tid), -1, true)
			if err != nil {
				_ = unix.Close(lfd)
				errs = append(errs, fmt.Sprintf("tid %d %s/mem-stores: %v", tid, pmu.name, err))
				continue
			}
			c.loadFds = append(c.loadFds, lfd)
			c.storeFds = append(c.storeFds, sfd)
		}
	}
	if len(c.loadFds) == 0 {
		return nil, fmt.Errorf("could not open mem-loads/mem-stores for pid %d: %s", pid, strings.Join(errs, "; "))
	}
	return c, nil
}

// Enable resets and enables all counters.
func (c *CountersFds) Enable() error {
	for _, fd := range c.allFds() {
		if err := ioctlNoArg(fd, unix.PERF_EVENT_IOC_RESET); err != nil {
			return fmt.Errorf("resetting counter: %w", err)
		}
		if err := ioctlNoArg(fd, unix.PERF_EVENT_IOC_ENABLE); err != nil {
			return fmt.Errorf("enabling counter: %w", err)
		}
	}
	return nil
}

// Read reads the current values from all load and store file descriptors
// and returns the sum of loads and stores
func (c *CountersFds) Read() (loads, stores uint64, err error) {
	for _, fd := range c.loadFds {
		v, rerr := readCounter(fd)
		if rerr != nil {
			return 0, 0, rerr
		}
		loads += v
	}
	for _, fd := range c.storeFds {
		v, rerr := readCounter(fd)
		if rerr != nil {
			return 0, 0, rerr
		}
		stores += v
	}
	return loads, stores, nil
}

// Close closes all file descriptors and clears the slices
func (c *CountersFds) Close() error {
	var firstErr error
	for _, fd := range c.allFds() {
		if err := unix.Close(fd); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	c.loadFds = nil
	c.storeFds = nil
	return firstErr
}

// allFds returns the load and store file descriptors in a single slice
func (c *CountersFds) allFds() []int {
	allFds := append([]int(nil), c.loadFds...)
	return append(allFds, c.storeFds...)
}

// openPerfEvent opens a perf event file descriptor for the given PMU type and config
// and specifying which PID or CPU the event should be linked to.
// With inherit, threads and processes created by the target are counted too.
// it returns the file descriptor
func openPerfEvent(pmuType uint32, config uint64, pid, cpu int32, inherit bool) (int, error) {
	attr := &unix.PerfEventAttr{
		Type:   pmuType,
		Config: config,
		Size:   uint32(unsafe.Sizeof(unix.PerfEventAttr{})),
		Bits:   unix.PerfBitExcludeHv | unix.PerfBitExcludeIdle,
	}
	if inherit {
		attr.Bits |= unix.PerfBitInherit
	}
	fd, err := unix.PerfEventOpen(attr, int(pid), int(cpu), -1, unix.PERF_FLAG_FD_CLOEXEC)
	if err != nil {
		return -1, err
	}
	return fd, nil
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

// ioctlNoArg performs an ioctl to the given file descriptor with no argument
func ioctlNoArg(fd int, req uint) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(req), 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// discoverPMUs searches sysfs for CPU PMUs that expose mem-loads and
// mem-stores events. On hybrid Intel systems this returns both cpu_core and
// cpu_atom.
func discoverPMUs() ([]pmuInfo, error) {
	base := "/sys/bus/event_source/devices"
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil, fmt.Errorf("listing PMUs: %w", err)
	}

	var pmus []pmuInfo
	// Iterate over all directories in sys/bus/event_source/devices
	for _, entry := range entries {
		pmuPath := filepath.Join(base, entry.Name())
		info, err := os.Stat(pmuPath)
		// Skip if not a directory or if stat fails
		if err != nil || !info.IsDir() {
			continue
		}
		// Check if events directory exists
		eventsDir := filepath.Join(pmuPath, "events")
		if _, err := os.Stat(eventsDir); err != nil {
			continue
		}
		// Read mem-loads and mem-stores event configurations
		loadConfig, lerr := readEventConfig(filepath.Join(eventsDir, "mem-loads"))
		storeConfig, serr := readEventConfig(filepath.Join(eventsDir, "mem-stores"))
		if lerr != nil || serr != nil {
			continue
		}
		// Read PMU type
		pmuType, err := readPMUType(pmuPath)
		if err != nil {
			continue
		}

		pmus = append(pmus, pmuInfo{
			name:    entry.Name(),
			pmuType: pmuType,
			load:    loadConfig,
			store:   storeConfig,
		})
	}
	// If no PMUs found, return an error
	if len(pmus) == 0 {
		return nil, fmt.Errorf("no CPU PMUs with mem-loads/mem-stores events found")
	}
	return pmus, nil
}

// readPMUType reads the PMU type from the type file in sysfs
func readPMUType(pmuPath string) (uint32, error) {
	data, err := os.ReadFile(filepath.Join(pmuPath, "type"))
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 32)
	if err != nil {
		return 0, err
	}
	return uint32(n), nil
}

// readEventConfig reads the event configuration from a sysfs event file
func readEventConfig(path string) (uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	// sysfs event files are fixed-size and may contain trailing null bytes.
	s := strings.TrimSpace(string(data))
	s = strings.Trim(s, "\x00")
	return parseEventConfig(s)
}

func parseEventConfig(s string) (uint64, error) {
	fields := strings.Split(s, ",")
	var event, umask, ldlat uint64
	hasEvent, hasUmask := false, false
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		kv := strings.SplitN(f, "=", 2)
		if len(kv) != 2 {
			continue
		}
		key := strings.TrimSpace(kv[0])
		valStr := strings.TrimSpace(kv[1])
		val, err := strconv.ParseUint(valStr, 0, 64)
		if err != nil {
			return 0, fmt.Errorf("parsing %q: %w", f, err)
		}
		switch key {
		case "event":
			event = val
			hasEvent = true
		case "umask":
			umask = val
			hasUmask = true
		case "ldlat":
			ldlat = val
		}
	}
	if !hasEvent || !hasUmask {
		return 0, fmt.Errorf("incomplete event config %q", s)
	}
	// x86 raw event encoding used by the kernel:
	//   bits 0-7:  event select
	//   bits 8-15: unit mask
	//   bits 32-47: load latency threshold
	return event | (umask << 8) | (ldlat << 32), nil
}
