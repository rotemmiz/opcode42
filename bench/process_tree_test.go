//go:build bench && (darwin || linux)

package bench

import (
	"math"
	"testing"
	"time"
)

func TestProcessPhaseKeepsCPUFromExitedHelpers(t *testing.T) {
	samples := []treeSample{
		{Processes: []processReading{{PID: 1, Start: "daemon", RSSKiB: 1000, CPUSeconds: 1}}},
		{Processes: []processReading{
			{PID: 1, Start: "daemon", RSSKiB: 1500, CPUSeconds: 2},
			{PID: 2, Start: "first", RSSKiB: 500, CPUSeconds: 0.5},
		}},
		{Processes: []processReading{
			{PID: 1, Start: "daemon", RSSKiB: 1600, CPUSeconds: 3},
			{PID: 2, Start: "second", RSSKiB: 100, CPUSeconds: 0.25},
		}},
	}
	result := summarizePhase(samples, 200*time.Millisecond)
	if result.CPUSeconds != 2.75 || result.PeakRSSKiB != 2000 || result.MedianRSSKiB != 1700 || result.WallMS != 200 {
		t.Fatalf("incorrect process-group metrics: %+v", result)
	}
}

func TestParseProcessCPUTime(t *testing.T) {
	got, err := psCPUSeconds("12:34.56")
	if err != nil || math.Abs(got-754.56) > 0.000001 {
		t.Fatalf("CPU seconds = %v, err = %v", got, err)
	}
}
