package resources

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withRoots points Detect at tempdir fixtures by setting the
// ZPINIT_CGROUP_ROOT and ZPINIT_PROC_ROOT overrides. t.Setenv handles
// cleanup. Empty string means "leave path unreadable so the source is
// skipped" — use a path inside t.TempDir that we haven't populated.
func withRoots(t *testing.T, cgroup, proc string) {
	t.Helper()
	if cgroup == "" {
		cgroup = filepath.Join(t.TempDir(), "nocgroup")
	}
	if proc == "" {
		proc = filepath.Join(t.TempDir(), "noproc")
	}
	t.Setenv("ZPINIT_CGROUP_ROOT", cgroup)
	t.Setenv("ZPINIT_PROC_ROOT", proc)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDetect_CgroupV2_Limited(t *testing.T) {
	cg := t.TempDir()
	proc := t.TempDir()
	// 200% of one CPU, period 100ms.
	writeFile(t, filepath.Join(cg, "cpu.max"), "200000 100000\n")
	writeFile(t, filepath.Join(cg, "memory.max"), "1073741824\n") // 1 GiB
	writeFile(t, filepath.Join(proc, "cpuinfo"), procCPUInfo(8))
	writeFile(t, filepath.Join(proc, "meminfo"), "MemTotal:       16777216 kB\n")
	withRoots(t, cg, proc)

	s := Detect()
	if s.CPUQuota != 2.0 {
		t.Errorf("CPUQuota = %v, want 2.0", s.CPUQuota)
	}
	if s.CPUCount != 2 {
		t.Errorf("CPUCount = %d, want 2", s.CPUCount)
	}
	if s.MemoryBytes != 1<<30 {
		t.Errorf("MemoryBytes = %d, want %d", s.MemoryBytes, 1<<30)
	}
}

func TestDetect_CPUSetWithoutQuota(t *testing.T) {
	// `docker run --cpuset-cpus=0-2` without `--cpus`: no CFS quota,
	// so quota-based detection reports the host core count; the
	// cpuset is the real budget.
	cg := t.TempDir()
	proc := t.TempDir()
	writeFile(t, filepath.Join(cg, "cpu.max"), "max 100000\n")
	writeFile(t, filepath.Join(cg, "cpuset.cpus.effective"), "0-2\n")
	writeFile(t, filepath.Join(proc, "cpuinfo"), procCPUInfo(16))
	withRoots(t, cg, proc)

	s := Detect()
	if s.CPUCount != 3 {
		t.Errorf("CPUCount = %d, want 3 (cpuset 0-2)", s.CPUCount)
	}
}

func TestDetect_CPUSetV1(t *testing.T) {
	cg := t.TempDir()
	proc := t.TempDir()
	writeFile(t, filepath.Join(cg, "cpuset", "cpuset.effective_cpus"), "0,4-5\n")
	writeFile(t, filepath.Join(proc, "cpuinfo"), procCPUInfo(16))
	withRoots(t, cg, proc)

	s := Detect()
	if s.CPUCount != 3 {
		t.Errorf("CPUCount = %d, want 3 (cpuset 0,4-5)", s.CPUCount)
	}
}

func TestCountCPUList(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"0", 1},
		{"0-3", 4},
		{"0-3,8,10-11", 7},
		{"", 0},
		{"garbage", 0},
		{"3-1", 0},
	}
	for _, c := range cases {
		if got := countCPUList(c.in); got != c.want {
			t.Errorf("countCPUList(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestDetect_CgroupV2_Unlimited_FallsBackToProc(t *testing.T) {
	cg := t.TempDir()
	proc := t.TempDir()
	writeFile(t, filepath.Join(cg, "cpu.max"), "max 100000\n")
	writeFile(t, filepath.Join(cg, "memory.max"), "max\n")
	writeFile(t, filepath.Join(proc, "cpuinfo"), procCPUInfo(4))
	writeFile(t, filepath.Join(proc, "meminfo"), "MemTotal:       8388608 kB\n")
	withRoots(t, cg, proc)

	s := Detect()
	if s.CPUCount != 4 {
		t.Errorf("CPUCount = %d, want 4 (cgroup unlimited, /proc says 4)", s.CPUCount)
	}
	if s.MemoryBytes != 8*1024*1024*1024 {
		t.Errorf("MemoryBytes = %d, want 8 GiB", s.MemoryBytes)
	}
}

func TestDetect_CgroupV1(t *testing.T) {
	cg := t.TempDir()
	proc := t.TempDir()
	writeFile(t, filepath.Join(cg, "cpu", "cpu.cfs_quota_us"), "150000\n")
	writeFile(t, filepath.Join(cg, "cpu", "cpu.cfs_period_us"), "100000\n")
	writeFile(t, filepath.Join(cg, "memory", "memory.limit_in_bytes"), "536870912\n") // 512 MiB
	writeFile(t, filepath.Join(proc, "cpuinfo"), procCPUInfo(8))
	writeFile(t, filepath.Join(proc, "meminfo"), "MemTotal:       16777216 kB\n")
	withRoots(t, cg, proc)

	s := Detect()
	if s.CPUQuota != 1.5 {
		t.Errorf("CPUQuota = %v, want 1.5", s.CPUQuota)
	}
	if s.CPUCount != 1 {
		t.Errorf("CPUCount = %d, want 1 (floor of 1.5)", s.CPUCount)
	}
	if s.MemoryBytes != 512*1024*1024 {
		t.Errorf("MemoryBytes = %d, want 512 MiB", s.MemoryBytes)
	}
}

func TestDetect_CgroupV1_UnlimitedSentinel(t *testing.T) {
	cg := t.TempDir()
	proc := t.TempDir()
	writeFile(t, filepath.Join(cg, "cpu", "cpu.cfs_quota_us"), "-1\n")
	writeFile(t, filepath.Join(cg, "cpu", "cpu.cfs_period_us"), "100000\n")
	// Near-MaxInt64 sentinel used by cgroup v1 for "unlimited".
	writeFile(t, filepath.Join(cg, "memory", "memory.limit_in_bytes"), "9223372036854771712\n")
	writeFile(t, filepath.Join(proc, "cpuinfo"), procCPUInfo(2))
	writeFile(t, filepath.Join(proc, "meminfo"), "MemTotal:       4194304 kB\n")
	withRoots(t, cg, proc)

	s := Detect()
	if s.CPUCount != 2 {
		t.Errorf("CPUCount = %d, want 2 (v1 quota -1 means unlimited)", s.CPUCount)
	}
	if s.MemoryBytes != 4*1024*1024*1024 {
		t.Errorf("MemoryBytes = %d, want 4 GiB (v1 huge sentinel ignored)", s.MemoryBytes)
	}
}

func TestDetect_NoCgroup_ProcOnly(t *testing.T) {
	proc := t.TempDir()
	writeFile(t, filepath.Join(proc, "cpuinfo"), procCPUInfo(3))
	writeFile(t, filepath.Join(proc, "meminfo"), "MemTotal:       2097152 kB\n")
	withRoots(t, "", proc)

	s := Detect()
	if s.CPUCount != 3 {
		t.Errorf("CPUCount = %d, want 3", s.CPUCount)
	}
	if s.MemoryBytes != 2*1024*1024*1024 {
		t.Errorf("MemoryBytes = %d, want 2 GiB", s.MemoryBytes)
	}
}

func TestDetect_MinOfSources(t *testing.T) {
	// Container inside a VM: VM has 8 vCPUs, cgroup limits to 2.
	cg := t.TempDir()
	proc := t.TempDir()
	writeFile(t, filepath.Join(cg, "cpu.max"), "200000 100000\n")
	writeFile(t, filepath.Join(cg, "memory.max"), "1073741824\n")
	writeFile(t, filepath.Join(proc, "cpuinfo"), procCPUInfo(8))
	writeFile(t, filepath.Join(proc, "meminfo"), "MemTotal:       16777216 kB\n")
	withRoots(t, cg, proc)

	s := Detect()
	if s.CPUCount != 2 {
		t.Errorf("CPUCount = %d, want 2 (cgroup is more restrictive)", s.CPUCount)
	}
	if s.MemoryBytes != 1<<30 {
		t.Errorf("MemoryBytes = %d, want 1 GiB (cgroup is more restrictive)", s.MemoryBytes)
	}
}

func TestWithReserves(t *testing.T) {
	s := Snapshot{CPUQuota: 4.0, CPUCount: 4, MemoryBytes: 4 * 1024 * 1024 * 1024}
	r := s.WithReserves(0.5, 256*1024*1024)
	if r.CPUQuota != 3.5 {
		t.Errorf("CPUQuota = %v, want 3.5", r.CPUQuota)
	}
	if r.CPUCount != 3 {
		t.Errorf("CPUCount = %d, want 3", r.CPUCount)
	}
	if r.MemoryBytes != 4*1024*1024*1024-256*1024*1024 {
		t.Errorf("MemoryBytes wrong: %d", r.MemoryBytes)
	}
}

// ZPINIT_MEMORY_BYTES=0 means "unlimited or undetected". A reserve as
// large as the limit must never produce it: a 256 MiB container under
// a fleet-wide 512 MiB reserve would tell its services that memory is
// unlimited. The reserve is left unapplied instead.
func TestWithReserves_MemoryReserveNeverYieldsUnlimited(t *testing.T) {
	const mib = 1024 * 1024
	cases := []struct {
		name    string
		limit   uint64
		reserve uint64
		want    uint64
		exceeds bool
	}{
		{"reserve below limit", 1024 * mib, 256 * mib, 768 * mib, false},
		{"reserve above limit", 256 * mib, 512 * mib, 256 * mib, true},
		{"reserve equals limit", 256 * mib, 256 * mib, 256 * mib, true},
		{"no reserve", 256 * mib, 0, 256 * mib, false},
		{"unlimited stays unlimited", 0, 512 * mib, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := Snapshot{CPUQuota: 2, CPUCount: 2, MemoryBytes: c.limit}
			if got := s.WithReserves(0, c.reserve).MemoryBytes; got != c.want {
				t.Errorf("MemoryBytes = %d, want %d", got, c.want)
			}
			if got := ReserveExceedsMemory(s, c.reserve); got != c.exceeds {
				t.Errorf("ReserveExceedsMemory = %v, want %v", got, c.exceeds)
			}
		})
	}
}

func TestWithReserves_FloorAtOne(t *testing.T) {
	s := Snapshot{CPUQuota: 0.5, CPUCount: 1}
	r := s.WithReserves(1.0, 0)
	if r.CPUCount != 1 {
		t.Errorf("CPUCount = %d, want 1 (floor enforced)", r.CPUCount)
	}
}

func TestEnvVars_Formatting(t *testing.T) {
	cases := []struct {
		quota float64
		want  string
	}{
		{1.0, "1"},
		{1.5, "1.5"},
		{2.25, "2.25"},
		{0.0, "0"},
	}
	for _, c := range cases {
		s := Snapshot{CPUQuota: c.quota, CPUCount: cpuFloor(c.quota), MemoryBytes: 0}
		got := s.EnvVars()[EnvCPUQuota]
		if got != c.want {
			t.Errorf("quota %v: got %q, want %q", c.quota, got, c.want)
		}
	}
}

func TestEnvVars_KeysComplete(t *testing.T) {
	s := Snapshot{CPUQuota: 2.0, CPUCount: 2, MemoryBytes: 1024}
	env := s.EnvVars()
	for _, k := range []string{EnvCPUCount, EnvCPUQuota, EnvMemoryBytes} {
		if _, ok := env[k]; !ok {
			t.Errorf("missing env key %q", k)
		}
	}
	if env[EnvCPUCount] != "2" {
		t.Errorf("CPU count: %q", env[EnvCPUCount])
	}
	if env[EnvMemoryBytes] != "1024" {
		t.Errorf("memory: %q", env[EnvMemoryBytes])
	}
}

// procCPUInfo synthesizes a /proc/cpuinfo with n processor lines.
func procCPUInfo(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString("processor\t: ")
		b.WriteString(itoa(i))
		b.WriteString("\nvendor_id\t: TestVendor\n\n")
	}
	return b.String()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var out []byte
	for n > 0 {
		out = append([]byte{byte('0' + n%10)}, out...)
		n /= 10
	}
	return string(out)
}

// TestDetect_MachineNoLimits is the microVM shape: zpinit is the
// kernel's init, sits in the root cgroup (which has no cpu.max or
// memory.max at all), and the vCPUs and RAM ARE the budget. Detection
// must fall through to /proc and report the machine's real size,
// never zero and never an error, so ZPINIT_CPU_COUNT /
// ZPINIT_MEMORY_BYTES and replicas = "auto" are right in a VM.
func TestDetect_MachineNoLimits(t *testing.T) {
	cg := t.TempDir()
	proc := t.TempDir()
	// The root cgroup of a guest: controllers listed, no limit files.
	writeFile(t, filepath.Join(cg, "cgroup.controllers"), "cpuset cpu io memory pids\n")
	writeFile(t, filepath.Join(cg, "cpu.stat"), "usage_usec 0\n")
	writeFile(t, filepath.Join(proc, "cpuinfo"), procCPUInfo(2))
	writeFile(t, filepath.Join(proc, "meminfo"), "MemTotal:        1003520 kB\n")
	withRoots(t, cg, proc)

	s := Detect()
	if s.CPUCount != 2 || s.CPUQuota != 2.0 {
		t.Errorf("CPU = %d (quota %v), want the machine's 2 vCPUs", s.CPUCount, s.CPUQuota)
	}
	if s.MemoryBytes != 1003520*1024 {
		t.Errorf("MemoryBytes = %d, want MemTotal %d", s.MemoryBytes, 1003520*1024)
	}
	env := s.EnvVars()
	if env[EnvCPUCount] != "2" || env[EnvMemoryBytes] == "" || env[EnvMemoryBytes] == "0" {
		t.Errorf("env = %v", env)
	}
}
