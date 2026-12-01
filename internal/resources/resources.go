// Package resources detects the container's effective CPU and memory
// budget from cgroupfs (v2 unified, v1 legacy) and /proc, and exposes
// the result to children via env variables.
//
// In a container, cgroup limits are authoritative. In a microVM (or
// bare metal), the kernel only sees the allocated vCPUs / memory, so
// /proc is authoritative. Both can be true at once (a container inside
// a VM), so we take the min of every source we can read.
//
// Test hooks: ZPINIT_CGROUP_ROOT and ZPINIT_PROC_ROOT override the
// canonical /sys/fs/cgroup and /proc paths. Production always reads
// the canonical paths.
package resources

import (
	"bufio"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Env variable names zpinit injects into every child's environment.
// Operator [env] tables (globals + per-service) may not set these;
// validation rejects them so the detected values are never silently
// shadowed.
const (
	EnvCPUCount    = "ZPINIT_CPU_COUNT"
	EnvCPUQuota    = "ZPINIT_CPU_QUOTA"
	EnvMemoryBytes = "ZPINIT_MEMORY_BYTES"
)

// Snapshot is the resource budget detected at one moment in time.
// CPUQuota is the fractional CPU count (e.g. 1.5 for "150% of one
// core"); CPUCount is its integer floor, clamped at a minimum of 1.
// MemoryBytes is the byte budget; 0 means "unlimited or unknown" —
// children that read the env var will see "0" and can treat that as
// "no limit applied."
type Snapshot struct {
	CPUQuota    float64
	CPUCount    int
	MemoryBytes uint64
	// CgroupResolved reports whether zpinit located THIS process's own
	// cgroup directory (via /proc/self/cgroup + /proc/self/mountinfo)
	// rather than assuming the cgroupfs mount root. When false the
	// numbers above may describe the host instead of the container:
	// under `--cgroupns=host` and similar layouts the mount root holds
	// no cpu.max/memory.max, so detection falls through to /proc and
	// reports the whole machine. Treat false as "unverified", never as
	// "no limit". Not an exposed dimension: it is absent from EnvVars
	// and ignored by the watcher's change comparison.
	CgroupResolved bool
}

// Detect reads cgroupfs and /proc and returns the most restrictive
// view: min of every source that reported a finite value. Sources
// that report "unlimited" or fail to parse are skipped, not treated
// as zero.
func Detect() Snapshot {
	procRoot := procRootPath()

	procCPU := procCPUCount(procRoot)
	procMem := procMemoryBytes(procRoot)
	layout := resolveCgroupLayout()
	cgCPU, cgMem := readCgroup(layout)
	csCPU := readCPUSetCount(layout)

	cpu := float64(procCPU)
	if cgCPU > 0 && cgCPU < cpu {
		cpu = cgCPU
	}
	// `--cpuset-cpus` without `--cpus` sets no CFS quota, so the
	// quota-based sources above report the host's full core count;
	// the cpuset is the real budget then. Min alongside the others.
	if csCPU > 0 && float64(csCPU) < cpu {
		cpu = float64(csCPU)
	}
	if cpu <= 0 {
		// /proc was unreadable and cgroup said unlimited; fall back
		// to Go's view so we always report something usable.
		cpu = float64(runtime.NumCPU())
	}

	mem := procMem
	if cgMem > 0 && (mem == 0 || cgMem < mem) {
		mem = cgMem
	}

	return Snapshot{
		CPUQuota:       cpu,
		CPUCount:       cpuFloor(cpu),
		MemoryBytes:    mem,
		CgroupResolved: layout.resolved,
	}
}

// procRootPath resolves the /proc root Detect reads, honouring the
// ZPINIT_PROC_ROOT test override. The cgroup side is not a single root
// any more; see resolveCgroupLayout, which owns ZPINIT_CGROUP_ROOT.
func procRootPath() string {
	if r := os.Getenv("ZPINIT_PROC_ROOT"); r != "" {
		return r
	}
	return "/proc"
}

// cgroupLimitPaths lists every cgroup file whose contents feed a limit
// into Detect, across BOTH hierarchy versions. The live watcher arms an
// inotify watch on each one; paths absent on this host simply fail to
// arm with ENOENT and are skipped, so no v1-vs-v2 branch is needed here.
//
// Keep in sync with readCgroupV2 / readCgroupV1 / readCPUSetCount: a
// limit source that is read but not listed here can change without ever
// waking the watcher, leaving detection stale until the backstop poll.
// The /proc sources are deliberately absent — the kernel does not write
// them through the VFS, so there is nothing for inotify to observe.
func cgroupLimitPaths(l cgroupLayout) []string {
	var out []string
	if l.v2 != "" {
		out = append(out,
			filepath.Join(l.v2, "cpu.max"),
			filepath.Join(l.v2, "memory.max"),
			filepath.Join(l.v2, "cpuset.cpus.effective"),
		)
	}
	if d := l.v1dir("cpu"); d != "" {
		out = append(out,
			filepath.Join(d, "cpu.cfs_quota_us"),
			filepath.Join(d, "cpu.cfs_period_us"),
		)
	}
	if d := l.v1dir("memory"); d != "" {
		out = append(out, filepath.Join(d, "memory.limit_in_bytes"))
	}
	if d := l.v1dir("cpuset"); d != "" {
		out = append(out,
			filepath.Join(d, "cpuset.effective_cpus"),
			filepath.Join(d, "cpuset.cpus"),
		)
	}
	return out
}

// WithReserves returns a snapshot reduced by the operator-configured
// reservations. Reserves below zero are clamped; CPU below 1 floor is
// also clamped (we always advertise at least one CPU to children).
//
// A memory reserve that would consume the whole detected limit is NOT
// applied (see ReserveExceedsMemory): the result would be 0, and 0 is
// the "unlimited or undetected" sentinel of ZPINIT_MEMORY_BYTES. A
// 256 MiB container under a fleet-wide 512 MiB reserve must not tell
// its services that memory is unlimited. Any positive floor would be
// an invented number; the real limit is the only honest answer left.
func (s Snapshot) WithReserves(reserveCPU float64, reserveMemory uint64) Snapshot {
	cpu := s.CPUQuota - reserveCPU
	if cpu < 0 {
		cpu = 0
	}
	mem := s.MemoryBytes
	if mem > reserveMemory {
		mem -= reserveMemory
	}
	return Snapshot{
		CPUQuota:       cpu,
		CPUCount:       cpuFloor(cpu),
		MemoryBytes:    mem,
		CgroupResolved: s.CgroupResolved,
	}
}

// ReserveExceedsMemory reports whether reserveMemory is as large as
// the memory limit in s (a raw Detect result, before WithReserves) or
// larger. WithReserves leaves the limit unreduced in that case;
// callers use this to tell the operator.
func ReserveExceedsMemory(s Snapshot, reserveMemory uint64) bool {
	return s.MemoryBytes > 0 && reserveMemory >= s.MemoryBytes
}

// ChangedDimensions lists the resource dimensions whose exposed value
// differs between prev and next (see Change.Dimensions). Empty means
// the two snapshots look the same to every service.
func ChangedDimensions(prev, next Snapshot) []string {
	return changedDimensions(prev, next)
}

// EnvVars renders the snapshot as the three canonical env keys that
// zpinit injects into every child's environment.
func (s Snapshot) EnvVars() map[string]string {
	return map[string]string{
		EnvCPUCount:    strconv.Itoa(s.CPUCount),
		EnvCPUQuota:    formatQuota(s.CPUQuota),
		EnvMemoryBytes: strconv.FormatUint(s.MemoryBytes, 10),
	}
}

func cpuFloor(q float64) int {
	n := int(q)
	if n < 1 {
		n = 1
	}
	return n
}

func formatQuota(q float64) string {
	if q <= 0 {
		return "0"
	}
	s := strconv.FormatFloat(q, 'f', 2, 64)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	if s == "" {
		return "0"
	}
	return s
}

func readCgroup(l cgroupLayout) (float64, uint64) {
	if l.v2 != "" {
		if v2cpu, v2mem, ok := readCgroupV2(l.v2); ok {
			return v2cpu, v2mem
		}
	}
	return readCgroupV1(l.v1dir("cpu"), l.v1dir("memory"))
}

// readCgroupV2 reads the unified hierarchy. ok=true if either file
// existed (we treat the v2 root as present and authoritative for
// either dimension once we see one of its files), so the caller
// doesn't fall through to v1 on a mixed system.
func readCgroupV2(root string) (float64, uint64, bool) {
	cpu, cpuFound := readV2CPU(filepath.Join(root, "cpu.max"))
	mem, memFound := readV2Memory(filepath.Join(root, "memory.max"))
	if !cpuFound && !memFound {
		return 0, 0, false
	}
	return cpu, mem, true
}

func readV2CPU(path string) (float64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(data))
	if len(fields) != 2 {
		return 0, true
	}
	if fields[0] == "max" {
		return 0, true
	}
	quota, err1 := strconv.ParseInt(fields[0], 10, 64)
	period, err2 := strconv.ParseInt(fields[1], 10, 64)
	if err1 != nil || err2 != nil || period <= 0 || quota <= 0 {
		return 0, true
	}
	return float64(quota) / float64(period), true
}

func readV2Memory(path string) (uint64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(data))
	if s == "max" {
		return 0, true
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, true
	}
	return n, true
}

func readCgroupV1(cpuDir, memDir string) (float64, uint64) {
	quota := readInt64(filepath.Join(cpuDir, "cpu.cfs_quota_us"))
	period := readInt64(filepath.Join(cpuDir, "cpu.cfs_period_us"))
	var cpu float64
	if quota > 0 && period > 0 {
		cpu = float64(quota) / float64(period)
	}
	memRaw := readUint64(filepath.Join(memDir, "memory.limit_in_bytes"))
	var mem uint64
	// v1 uses a near-MaxInt64 sentinel for "unlimited". Anything
	// above 2^62 is treated as no limit; real container limits are
	// orders of magnitude below that.
	if memRaw > 0 && memRaw < (uint64(1)<<62) {
		mem = memRaw
	}
	return cpu, mem
}

// readCPUSetCount returns the number of CPUs in the container's
// cpuset, or 0 if no cpuset file is readable. Checked v2 first
// (unified hierarchy), then the v1 controller paths; the effective
// files are preferred because they reflect what the kernel actually
// granted after hierarchy constraints.
func readCPUSetCount(l cgroupLayout) int {
	var candidates []string
	if l.v2 != "" {
		candidates = append(candidates, filepath.Join(l.v2, "cpuset.cpus.effective"))
	}
	if d := l.v1dir("cpuset"); d != "" {
		candidates = append(candidates,
			filepath.Join(d, "cpuset.effective_cpus"), // v1
			filepath.Join(d, "cpuset.cpus"),           // v1 fallback
		)
	}
	for _, p := range candidates {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if n := countCPUList(strings.TrimSpace(string(data))); n > 0 {
			return n
		}
	}
	return 0
}

// countCPUList counts the CPUs in a kernel cpuset list string, e.g.
// "0-3,8,10-11" -> 7. Returns 0 for empty or malformed input (caller
// treats 0 as "no cpuset limit readable").
func countCPUList(s string) int {
	if s == "" {
		return 0
	}
	total := 0
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if i := strings.IndexByte(part, '-'); i >= 0 {
			lo, err1 := strconv.Atoi(part[:i])
			hi, err2 := strconv.Atoi(part[i+1:])
			if err1 != nil || err2 != nil || hi < lo {
				return 0
			}
			total += hi - lo + 1
		} else {
			if _, err := strconv.Atoi(part); err != nil {
				return 0
			}
			total++
		}
	}
	return total
}

// procCPUCount counts the "processor" lines in /proc/cpuinfo. Scanned
// line-by-line rather than ReadFile + strings.Split: this runs on
// every watcher poll (default 1s) for the daemon's whole life, and on
// a high-core host the split would allocate a large []string (plus the
// whole-file string) each tick. The scanner reuses one buffer.
func procCPUCount(procRoot string) int {
	f, err := os.Open(filepath.Join(procRoot, "cpuinfo"))
	if err != nil {
		return 0
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "processor") && strings.Contains(line, ":") {
			n++
		}
	}
	return n
}

// procMemoryBytes reads MemTotal from /proc/meminfo. Line-by-line scan
// for the same per-poll allocation reason as procCPUCount.
func procMemoryBytes(procRoot string) uint64 {
	f, err := os.Open(filepath.Join(procRoot, "meminfo"))
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		n, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0
		}
		// /proc/meminfo MemTotal is reported in kB.
		return n * 1024
	}
	return 0
}

func readInt64(path string) int64 {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	return n
}

func readUint64(path string) uint64 {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	return n
}
