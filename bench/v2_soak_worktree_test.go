//go:build bench && (darwin || linux)

package bench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	v2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

const (
	soakWorktreeRoute    = "/api/worktree"
	soakWorktreeStrategy = "probe-copy"
)

func soakWorktreeRoot(workspace string) string {
	return filepath.Join(filepath.Dir(workspace), "worktrees")
}

func prepareSoakWorkspace(dir, plugin string) ([]byte, error) {
	if !filepath.IsAbs(plugin) {
		return nil, fmt.Errorf("worktree plugin path must be absolute: %q", plugin)
	}
	if err := initBenchmarkProject(dir, "fixture"); err != nil {
		return nil, err
	}
	local, err := json.Marshal(map[string]any{
		"plugins": []map[string]any{{"package": plugin, "options": map[string]string{"strategy": soakWorktreeStrategy}}},
	})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "opencode.json"), local, 0o600); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"worktree": map[string]string{"directory": soakWorktreeRoot(dir)}})
}

func initBenchmarkProject(dir, initialCommit string) error {
	state := filepath.Dir(dir)
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + state,
		"XDG_CONFIG_HOME=" + filepath.Join(state, "config"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=Opcode42 Test",
		"GIT_AUTHOR_EMAIL=probe@example.invalid",
		"GIT_COMMITTER_NAME=Opcode42 Test",
		"GIT_COMMITTER_EMAIL=probe@example.invalid",
	}
	commands := [][]string{
		{"init", "-q", "--template="},
		{"commit", "-q", "--allow-empty", "-m", initialCommit},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, args := range commands {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = env
		if output, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("initialize benchmark project with git %s: %w: %s", args[0], err, strings.TrimSpace(string(output)))
		}
	}
	return nil
}

type soakWorktreeRow map[string]string

type soakWorktrees struct {
	client    pilotClient
	projectID string
	baseline  map[string]soakWorktreeRow
}

func newSoakWorktrees(ctx context.Context, client pilotClient) (*soakWorktrees, error) {
	w := &soakWorktrees{client: client}
	location, err := w.location(ctx, client.dir)
	if err != nil {
		return nil, err
	}
	if location.Directory != client.dir || location.Project.ID == "" ||
		location.Project.Directory != client.dir || location.Project.Canonical != client.dir {
		return nil, fmt.Errorf("unexpected soak project location: %+v", location)
	}
	w.projectID = location.Project.ID
	w.baseline, err = w.list(ctx)
	if err != nil {
		return nil, err
	}
	if _, ok := w.baseline[client.dir]; !ok {
		return nil, fmt.Errorf("soak worktree inventory has no canonical workspace %q", client.dir)
	}
	return w, nil
}

func (w *soakWorktrees) location(ctx context.Context, directory string) (v2.Location, error) {
	var location v2.Location
	query := url.Values{"location[directory]": {directory}}
	_, err := w.client.call(ctx, http.MethodGet, "/api/location?"+query.Encode(), nil, &location, http.StatusOK)
	return location, err
}

func (w *soakWorktrees) list(ctx context.Context) (map[string]soakWorktreeRow, error) {
	var rows []soakWorktreeRow
	query := url.Values{"projectID": {w.projectID}}
	if _, err := w.client.call(ctx, http.MethodGet, soakWorktreeRoute+"?"+query.Encode(), nil, &rows, http.StatusOK); err != nil {
		return nil, err
	}
	byDirectory := make(map[string]soakWorktreeRow, len(rows))
	for _, row := range rows {
		directory := row["directory"]
		if _, exists := byDirectory[directory]; !filepath.IsAbs(directory) || exists {
			return nil, fmt.Errorf("invalid or repeated directory in soak worktree inventory: %q", directory)
		}
		byDirectory[directory] = row
	}
	return byDirectory, nil
}

func (w *soakWorktrees) rotate(ctx context.Context, epoch int, use func(string) error) (err error) {
	name := fmt.Sprintf("checkout-%04d", epoch)
	checkout := filepath.Join(soakWorktreeRoot(w.client.dir), name)
	if _, exists := w.baseline[checkout]; exists {
		return fmt.Errorf("soak checkout %q already appears in the baseline inventory", checkout)
	}
	if err := requireSoakCheckoutAbsent(checkout); err != nil {
		return err
	}

	var created struct {
		Directory string `json:"directory"`
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		err = errors.Join(err, w.remove(cleanup, checkout, created.Directory == checkout))
	}()
	body := map[string]string{"projectID": w.projectID, "name": name}
	if _, err := w.client.call(ctx, http.MethodPost, soakWorktreeRoute, body, &created, http.StatusOK); err != nil {
		return err
	}
	if created.Directory != checkout {
		return fmt.Errorf("created soak worktree %q, want %q", created.Directory, checkout)
	}
	gitfile, err := os.Lstat(filepath.Join(checkout, ".git"))
	if err != nil {
		return fmt.Errorf("inspect soak checkout %q: %w", checkout, err)
	}
	if !gitfile.Mode().IsRegular() {
		return fmt.Errorf("soak checkout %q does not have a regular Git worktree marker", checkout)
	}
	rows, err := w.list(ctx)
	if err != nil {
		return err
	}
	if rows[checkout]["strategy"] != soakWorktreeStrategy {
		return fmt.Errorf("soak checkout %q has strategy %q, want %q", checkout, rows[checkout]["strategy"], soakWorktreeStrategy)
	}
	delete(rows, checkout)
	if !maps.EqualFunc(rows, w.baseline, maps.Equal[soakWorktreeRow, soakWorktreeRow]) {
		return fmt.Errorf("creating soak checkout %q changed the baseline worktree inventory", checkout)
	}
	location, err := w.location(ctx, checkout)
	if err != nil {
		return err
	}
	if location.Directory != checkout || location.Project.ID != w.projectID || location.Project.Canonical != w.client.dir {
		return fmt.Errorf("unexpected resolved location for soak checkout %q: %+v", checkout, location)
	}
	return use(checkout)
}

func (w *soakWorktrees) remove(ctx context.Context, checkout string, created bool) error {
	var err error
	if !created {
		// A create request can fail after making the checkout or saving its inventory row.
		var rows map[string]soakWorktreeRow
		rows, err = w.list(ctx)
		_, saved := rows[checkout]
		created = saved || requireSoakCheckoutAbsent(checkout) != nil
	}
	if created {
		body := map[string]any{"projectID": w.projectID, "directory": checkout, "force": false}
		_, removeErr := w.client.call(ctx, http.MethodDelete, soakWorktreeRoute, body, nil, http.StatusNoContent)
		err = errors.Join(err, removeErr)
	}
	rows, listErr := w.list(ctx)
	if listErr == nil && !maps.EqualFunc(rows, w.baseline, maps.Equal[soakWorktreeRow, soakWorktreeRow]) {
		listErr = fmt.Errorf("removing soak checkout %q did not restore the baseline worktree inventory", checkout)
	}
	return errors.Join(err, listErr, requireSoakCheckoutAbsent(checkout))
}

func requireSoakCheckoutAbsent(checkout string) error {
	if _, err := os.Lstat(checkout); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("inspect soak checkout %q: %w", checkout, err)
	}
	return fmt.Errorf("soak checkout %q exists on disk", checkout)
}
