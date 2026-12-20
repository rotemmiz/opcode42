//go:build bench && (linux || (darwin && !cgo))

package bench

const hasDarwinRusage = false

func readDarwinProcessUsage(_ *processReading) error { return nil }
