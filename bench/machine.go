package bench

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/metrics"
)

// Header is the first line of every results file:
// "local · <CPU> · <RAM> · Go <version> · GOMAXPROCS=<n> · power=<mains|battery|unknown>".
func Header() string {
	ram := "RAM unknown"
	if n, err := metrics.PhysicalRAM(); err == nil {
		ram = fmt.Sprintf("%.1f GiB RAM", float64(n)/(1<<30))
	}
	return fmt.Sprintf("local · %s · %s · Go %s · GOMAXPROCS=%d · power=%s", CPUModel(), ram, strings.TrimPrefix(runtime.Version(), "go"), runtime.GOMAXPROCS(0), PowerSource())
}

// CPUModel reads the CPU model name on Linux.
func CPUModel() string {
	v := cpuinfo("model name")
	if v == "" {
		return runtime.GOARCH + " (CPU model unknown)"
	}
	return v
}

func cpuinfo(key string) string {
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }() // read-only
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), ":"); ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// readFirst returns the trimmed first line of the first readable path, or "".
func readFirst(paths ...string) string {
	for _, p := range paths {
		b, err := os.ReadFile(p) //nolint:gosec // fixed system paths
		if err == nil {
			line, _, _ := strings.Cut(string(b), "\n")
			return strings.TrimSpace(line)
		}
	}
	return ""
}

func osName() string {
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return runtime.GOOS
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
			return strings.Trim(v, `"`)
		}
	}
	return runtime.GOOS
}

// PowerSource is "mains", "battery" or "unknown": on battery the CPU may be
// throttled, so every results file says which it was when it was written.
func PowerSource() string {
	dirs, _ := filepath.Glob("/sys/class/power_supply/*")
	src := "unknown"
	for _, d := range dirs {
		if readFirst(filepath.Join(d, "type")) != "Mains" {
			continue
		}
		if readFirst(filepath.Join(d, "online")) == "1" {
			return "mains"
		}
		src = "battery"
	}
	return src
}

func power() string {
	dirs, _ := filepath.Glob("/sys/class/power_supply/*")
	var parts []string
	for _, d := range dirs {
		typ := readFirst(filepath.Join(d, "type"))
		switch typ {
		case "Mains":
			parts = append(parts, "mains online="+readFirst(filepath.Join(d, "online")))
		case "Battery":
			parts = append(parts, "battery status="+readFirst(filepath.Join(d, "status")))
		}
	}
	if len(parts) == 0 {
		return "unavailable (no /sys/class/power_supply entries visible)"
	}
	return strings.Join(parts, ", ")
}

// MachineReport is results/raw/machine.txt: the header, then the machine in
// detail (R46, FAIRNESS item 9).
func MachineReport() string {
	var sb strings.Builder
	p := func(k, v string) { fmt.Fprintf(&sb, "%-12s %s\n", k+":", v) }
	sb.WriteString(Header() + "\n")
	p("recorded", time.Now().UTC().Format(time.RFC3339))
	p("cpu", CPUModel())
	p("cpus", fmt.Sprintf("%d logical (runtime.NumCPU)", runtime.NumCPU()))
	if n, err := metrics.PhysicalRAM(); err == nil {
		p("ram", fmt.Sprintf("%d bytes (%.1f GiB, /proc/meminfo MemTotal)", n, float64(n)/(1<<30)))
	} else {
		p("ram", "unknown: "+err.Error())
	}
	p("os", osName())
	p("kernel", readFirst("/proc/sys/kernel/osrelease"))
	p("go", runtime.Version()+" "+runtime.GOOS+"/"+runtime.GOARCH)
	p("gomaxprocs", fmt.Sprint(runtime.GOMAXPROCS(0)))
	if lim := debug.SetMemoryLimit(-1); lim == 1<<63-1 {
		p("gomemlimit", "unset")
	} else {
		p("gomemlimit", fmt.Sprint(lim))
	}
	gov := readFirst("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor")
	if gov == "" {
		gov = "unavailable (no cpufreq in this kernel; under WSL2 the Windows power plan governs)"
	}
	p("governor", gov)
	p("power", power())
	if v := readFirst("/proc/version"); strings.Contains(strings.ToLower(v), "microsoft") {
		p("virtualised", "yes: WSL2 (Hyper-V guest); timings include the VM")
	}
	p("bench flags", "go test -v -run=^$ -bench=. -benchmem -count=N -timeout 0 ./bench (no -race, no debug flags)")
	return sb.String()
}
