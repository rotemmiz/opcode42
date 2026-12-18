package serverv2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

const goHeapDumpHeader = "go1.7 heap dump\n"

// A snapshot stops the whole runtime. Queue requests across all listeners.
var heapDumpSlot = make(chan struct{}, 1)

func heapDumpHandler(defaultDirectory string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		directory, reason := queryString(r.URL.RawQuery, "directory")
		if reason != "" {
			writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "directory", reason))
			return
		}
		target := defaultDirectory
		if directory != nil {
			if !filepath.IsAbs(*directory) {
				writeInvalidField(w, "directory must be an absolute path", "directory", "")
				return
			}
			target = *directory
		}
		select {
		case heapDumpSlot <- struct{}{}:
			defer func() { <-heapDumpSlot }()
		case <-r.Context().Done():
			return
		}
		if r.Context().Err() != nil {
			return
		}
		result, err := writeHeapDump(r.Context(), target)
		if err != nil {
			writeUnexpectedMessage(w, r, err, "Failed to write heap snapshot: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

type heapDumpResult struct {
	Path   string `json:"path"`
	PID    int    `json:"pid"`
	Memory struct {
		RSS          any    `json:"rss"`
		HeapTotal    uint64 `json:"heapTotal"`
		HeapUsed     uint64 `json:"heapUsed"`
		External     uint64 `json:"external"`
		ArrayBuffers uint64 `json:"arrayBuffers"`
	} `json:"memory"`
}

func writeHeapDump(ctx context.Context, directory string) (result heapDumpResult, err error) {
	directory, err = filepath.Abs(directory)
	if err != nil {
		return result, err
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return result, err
	}
	result.PID = os.Getpid()
	file, err := os.CreateTemp(directory, fmt.Sprintf("heap-%d-*.heapdump", result.PID))
	if err != nil {
		return result, err
	}
	defer func() {
		err = errors.Join(err, file.Close())
		if err != nil {
			_ = os.Remove(file.Name())
		}
	}()

	result.Path = file.Name()
	result.Memory.RSS = heapDumpRSS(ctx, result.PID)
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	result.Memory.HeapTotal, result.Memory.HeapUsed = stats.HeapSys, stats.HeapAlloc
	// Go does not track the JavaScript-specific external and ArrayBuffer counters.
	debug.WriteHeapDump(file.Fd())
	// The runtime writes directly to the descriptor and does not return errors.
	// Check for a final record and propagate sync and close failures.
	end, err := file.Seek(-1, io.SeekEnd)
	if err != nil {
		return result, err
	}
	var header [len(goHeapDumpHeader)]byte
	if _, err := file.ReadAt(header[:], 0); err != nil {
		return result, err
	}
	var tail [1]byte
	if _, err := file.ReadAt(tail[:], end); err != nil {
		return result, err
	}
	if end <= int64(len(header)) || string(header[:]) != goHeapDumpHeader || tail[0] != 0 {
		return result, errors.New("incomplete Go heap dump")
	}
	return result, file.Sync()
}

func heapDumpRSS(ctx context.Context, pid int) any {
	if runtime.GOOS == "linux" {
		data, err := os.ReadFile("/proc/self/statm")
		fields := strings.Fields(string(data))
		if err == nil && len(fields) >= 2 {
			if pages, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				return pages * uint64(os.Getpagesize())
			}
		}
	}
	if runtime.GOOS == "darwin" {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if data, err := exec.CommandContext(ctx, "/bin/ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output(); err == nil {
			if kib, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64); err == nil {
				return kib * 1024
			}
		}
	}
	return "NaN"
}
