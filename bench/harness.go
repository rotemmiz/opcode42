//go:build bench

package bench

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// percentile returns the p-th percentile of a pre-sorted slice using linear
// interpolation between the two nearest ranks (the same method as NumPy's
// default and Go's gonum "linear" interpolation). Nearest-rank was rejected
// because for small n it snaps high percentiles onto the max sample by
// construction (e.g. p99 == max for n<=50), which makes the tail estimate a
// copy of the single worst observation rather than an interpolated estimate.
func percentile(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return sorted[0]
	}
	// Fractional rank in [0, n-1].
	rank := (p / 100) * float64(n-1)
	if rank <= 0 {
		return sorted[0]
	}
	if rank >= float64(n-1) {
		return sorted[n-1]
	}
	lo := int(rank)
	frac := rank - float64(lo)
	return sorted[lo] + frac*(sorted[lo+1]-sorted[lo])
}

// MachineInfo describes the host the baseline was measured on. It is embedded in
// every result file so a number can never be cited without its provenance.
type MachineInfo struct {
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	NumCPU   int    `json:"num_cpu"`
	GoVer    string `json:"go_version"`
	Hostname string `json:"hostname"`
	Model    string `json:"model,omitempty"`
}

func collectMachineInfo() MachineInfo {
	mi := MachineInfo{
		OS:     runtime.GOOS,
		Arch:   runtime.GOARCH,
		NumCPU: runtime.NumCPU(),
		GoVer:  runtime.Version(),
	}
	mi.Hostname, _ = os.Hostname()
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output(); err == nil {
			mi.Model = strings.TrimSpace(string(out))
		}
	} else {
		// Best-effort on linux: model name from /proc/cpuinfo.
		if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(line, "model name") {
					if idx := strings.Index(line, ":"); idx >= 0 {
						mi.Model = strings.TrimSpace(line[idx+1:])
						break
					}
				}
			}
		}
	}
	return mi
}
