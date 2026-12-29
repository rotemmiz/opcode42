//go:build bench && darwin && cgo

package bench

/*
#include <libproc.h>
#include <mach/mach_time.h>
#include <sys/resource.h>

static int read_process_rusage(int pid, struct rusage_info_v2 *usage) {
	return proc_pid_rusage(pid, RUSAGE_INFO_V2, (rusage_info_t *)usage);
}
*/
import "C"

import "fmt"

const hasDarwinRusage = true

var darwinCPUSecondsPerTick = func() float64 {
	var info C.mach_timebase_info_data_t
	if C.mach_timebase_info(&info) != 0 || info.denom == 0 {
		return 0
	}
	// libproc reports Mach ticks. Their length differs across architectures.
	return float64(info.numer) / float64(info.denom) / 1e9
}()

func readDarwinProcessUsage(row *processReading) error {
	var usage C.struct_rusage_info_v2
	result, err := C.read_process_rusage(C.int(row.PID), &usage)
	if result != 0 {
		return fmt.Errorf("read Darwin rusage for PID %d: %w", row.PID, err)
	}
	if darwinCPUSecondsPerTick == 0 {
		return fmt.Errorf("unavailable Darwin Mach timebase")
	}
	row.CPUSeconds = float64(usage.ri_user_time+usage.ri_system_time) * darwinCPUSecondsPerTick
	row.FootprintBytes = uint64(usage.ri_phys_footprint)
	row.WaitedCPU = float64(usage.ri_child_user_time+usage.ri_child_system_time) * darwinCPUSecondsPerTick
	return nil
}
