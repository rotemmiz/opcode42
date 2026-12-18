//go:build bench && (darwin || linux)

package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

// WriteProcessTreeReport samples the process tree rooted at pid during a fixed
// workload window. The driver and sampler run outside the measured tree.
func WriteProcessTreeReport(ctx context.Context, w io.Writer, pid int, interval, duration time.Duration) error {
	if pid <= 0 || interval <= 0 || duration < interval {
		return fmt.Errorf("expected a positive process ID and a duration of at least one sample interval")
	}
	sampler, err := newTreeSampler(pid)
	if err != nil {
		return err
	}
	report, err := samplePhase(ctx, sampler, interval, func(ctx context.Context) error {
		timer := time.NewTimer(duration)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	})
	if err != nil {
		return err
	}
	return json.NewEncoder(w).Encode(report)
}
