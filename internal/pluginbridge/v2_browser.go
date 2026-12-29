package pluginbridge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
)

const browserPluginID = "opencode.browser"

// V2BrowserCallback serves the packaged Browser plugin on its private peer.
type V2BrowserCallback func(ctx context.Context, directory string, owner *V2Plugin, method string, raw json.RawMessage) (any, error)

// EnableBrowser binds the daemon's gateway before the first location starts.
// The packaged worker dependency is required; configured plugins cannot opt in.
func (host *V2Host) EnableBrowser(callback V2BrowserCallback) bool {
	if callback == nil || host.script == "" {
		return false
	}
	entry := filepath.Join(filepath.Dir(host.script), "node_modules", "@opencode", "plugin-browser", "dist", "index.js")
	if info, err := os.Stat(entry); err != nil || !info.Mode().IsRegular() {
		return false
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if host.closed || host.browser != nil || len(host.scopes) != 0 {
		return false
	}
	host.browser = callback
	return true
}

// A daemon-wide Browser-only process shares its pinned policy module and caps
// across locations. A closed location peer must not stop other locations.
func (host *V2Host) connectBrowserWorker(ctx, lifetime context.Context, request v2WorkerRequest) (v2Worker, error) {
	host.mu.Lock()
	if host.closed {
		host.mu.Unlock()
		return v2Worker{}, context.Canceled
	}
	if err := ctx.Err(); err != nil {
		host.mu.Unlock()
		return v2Worker{}, err
	}
	if host.browserProcess != nil {
		select {
		case <-host.browserProcess.worker.done:
			host.browserProcess = nil
		default:
		}
	}
	if host.browserProcess == nil {
		process, err := host.startPluginProcess(host.ctx, "", "--browser-worker")
		if err != nil {
			host.mu.Unlock()
			return v2Worker{}, err
		}
		process.sharedUntilClose = true
		host.browserProcess = process
	}
	process := host.browserProcess
	host.mu.Unlock()
	return process.connect(ctx, lifetime, request)
}

// takeIdleBrowser detaches a process after the last Browser location has
// settled or finished eviction. The caller holds host.mu.
func (host *V2Host) takeIdleBrowser() *v2PluginProcess {
	if host.closed || host.evicting != 0 || host.browserProcess == nil {
		return nil
	}
	for _, scope := range host.scopes {
		if pluginPending(scope.ready) || slices.ContainsFunc(scope.specs, func(spec v2PluginSpec) bool { return spec.browser }) {
			return nil
		}
	}
	process := host.browserProcess
	host.browserProcess = nil
	return process
}

// BrowserDone tracks the precise owning peer, rather than the shared process.
func (plugin *V2Plugin) BrowserDone() <-chan struct{} {
	if !plugin.spec.browser || plugin.peer == nil {
		return nil
	}
	return plugin.peer.Done()
}

// CallBrowser dispatches gateway operations to the pinned attachment owner.
func (plugin *V2Plugin) CallBrowser(ctx context.Context, method string, params any) error {
	if plugin.BrowserDone() == nil || !plugin.running() {
		return errClosed
	}
	switch method {
	case "browser.socket.accept", "browser.socket.message", "browser.socket.end":
		_, err := plugin.peer.call(ctx, method, params)
		return err
	default:
		return errors.New("unknown Browser gateway operation")
	}
}
