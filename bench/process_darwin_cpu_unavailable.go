//go:build bench && (linux || (darwin && !cgo))

package bench

const hasDarwinRusage = false

func readDarwinProcessCPU(_ *processReading) error { return nil }
