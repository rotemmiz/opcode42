//go:build bench && (darwin || linux)

package bench

import (
	"math"
	"testing"
	"time"
)

func TestProcessPhaseAccountsForHelpers(t *testing.T) {
	samples := []treeSample{
		{Processes: []processReading{{PID: 1, Start: "daemon", RSSKiB: 1000, FootprintBytes: 700000, CPUSeconds: 1}}},
		{Processes: []processReading{
			{PID: 1, Start: "daemon", RSSKiB: 1500, FootprintBytes: 950000, CPUSeconds: 2},
			{PID: 2, Start: "first", RSSKiB: 500, FootprintBytes: 450000, CPUSeconds: 0.5},
		}},
		{Processes: []processReading{
			{PID: 1, Start: "daemon", RSSKiB: 1600, FootprintBytes: 1200000, CPUSeconds: 3},
			{PID: 2, Start: "second", RSSKiB: 100, FootprintBytes: 140000, CPUSeconds: 0.25},
		}},
	}
	result := summarizePhase(samples, 200*time.Millisecond)
	if result.CPUSeconds != 2.75 || result.PeakRSSKiB != 2000 || result.MedianRSSKiB != 1700 || result.WallMS != 200 {
		t.Fatalf("incorrect process-group metrics: %+v", result)
	}
	if result.MedianFootprintBytes == nil || *result.MedianFootprintBytes != 1340000 ||
		result.PeakFootprintBytes == nil || *result.PeakFootprintBytes != 1400000 {
		t.Fatalf("incorrect physical footprint metrics: %+v", result)
	}
}

func TestParseProcessCPUTime(t *testing.T) {
	got, err := psCPUSeconds("12:34.56")
	if err != nil || math.Abs(got-754.56) > 0.000001 {
		t.Fatalf("CPU seconds = %v, err = %v", got, err)
	}
}

func TestProcessInventoryKeepsExecutableSeparateFromIdentity(t *testing.T) {
	raw := []byte("10 9 9 8192 00:00.12 Sun Dec 13 21:02:51 2026 /tmp/pinned runtime/bin/bun\n")
	rows, err := processInventory(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Executable != "bun" || rows[0].Start != "Sun Dec 13 21:02:51 2026" {
		t.Fatalf("incorrect process executable or identity: %+v", rows)
	}
}
