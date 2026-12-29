package serverv2

import (
	"net/http"
	"slices"
	"strings"
	"sync"
)

func (routes *pluginRoutes) checkPackages(w http.ResponseWriter, r *http.Request) {
	location, directory, ok := routes.location(w, r)
	var input struct{ Target *string }
	if !ok || !decodeMutation(w, r, "pluginCheck", &input) {
		return
	}
	targets := routes.packageTargets(directory)
	if input.Target != nil {
		if !slices.Contains(targets, *input.Target) {
			writeUnknownPluginTargets(w, "target", "Plugin package is not in the current server inventory: "+*input.Target)
			return
		}
		targets = []string{*input.Target}
	}
	var checks sync.WaitGroup
	for _, target := range targets {
		checks.Go(func() { routes.host.CheckPackage(r.Context(), target) })
	}
	checks.Wait()
	routes.writeCatalog(w, location, directory)
}

func (routes *pluginRoutes) updatePackages(w http.ResponseWriter, r *http.Request) {
	_, directory, ok := routes.location(w, r)
	var input struct{ Targets []string }
	if !ok || !decodeMutation(w, r, "pluginUpdate", &input) {
		return
	}
	targets := routes.packageTargets(directory)
	var unknown []string
	for _, target := range input.Targets {
		if !slices.Contains(targets, target) {
			unknown = append(unknown, target)
		}
	}
	if len(unknown) != 0 {
		writeUnknownPluginTargets(w, "targets", "Plugin packages are not in the current server inventory: "+strings.Join(unknown, ", "))
		return
	}

	failures := make([]string, len(input.Targets))
	var updates sync.WaitGroup
	for i, target := range input.Targets {
		updates.Go(func() {
			if err := routes.host.UpdatePackage(r.Context(), target); err != nil {
				failures[i] = target + ": " + err.Error()
			}
		})
	}
	updates.Wait()
	failures = slices.DeleteFunc(failures, func(message string) bool { return message == "" })
	if len(failures) > 0 {
		writeServiceUnavailable(w, "plugin", "Failed to update plugin packages: "+strings.Join(failures, "; "))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (routes *pluginRoutes) packageTargets(directory string) []string {
	if routes.host == nil {
		return nil
	}
	return routes.host.PackageTargets(directory)
}

func writeUnknownPluginTargets(w http.ResponseWriter, field, message string) {
	writeJSON(w, http.StatusBadRequest, struct {
		apiError
		Field string `json:"field"`
	}{apiError{"InvalidRequestError", message}, field})
}
