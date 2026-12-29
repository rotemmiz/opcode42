package serverv2

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/transcript"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

func (turn *promptExecution) observeContinuationInstructions(ctx context.Context) error {
	if err := turn.loadReferenceScope(ctx); err != nil {
		return err
	}
	defer turn.runtime.writer.lockMutations()()
	if !turn.current() {
		return session.ErrNotFound
	}
	return turn.observeInstructions(ctx)
}

func (turn *promptExecution) loadReferenceScope(ctx context.Context) error {
	if turn.referenceScope != nil && turn.referenceScopeCurrent() {
		return nil
	}
	var err error
	turn.referenceScope, err = turn.runtime.referenceScope(ctx, turn.directory())
	return err
}

func (turn *promptExecution) referenceScopeCurrent() bool {
	if scope := turn.referenceScope; scope != nil {
		return scope.ctx.Err() == nil && scope.references.Load().pluginReady == turn.runtime.plugins.readiness(turn.directory())
	}
	return true
}

func (prompt *promptRuntime) referenceScope(ctx context.Context, directory string) (*configLocation, error) {
	if prompt.plugins == nil || prompt.plugins.config == nil {
		return nil, nil
	}
	return prompt.plugins.config.promptReferenceScope(ctx, directory)
}

func (prompt *promptRuntime) previewModel(ctx context.Context, row session.ReadRow, directory string, boundary transcript.ContextBoundary) (session.V2ModelPreview, error) {
	scope, err := prompt.referenceScope(ctx, directory)
	if err != nil {
		return session.V2ModelPreview{}, err
	}
	return prompt.writer.sessions.PreviewV2Model(ctx, row.ID, prompt.instructionEnvironment(ctx, row, directory),
		scope.referenceGuidance(), boundary)
}

func (scope *configLocation) referenceGuidance() []session.V2ReferenceInstruction {
	if scope != nil && scope.ctx.Err() == nil {
		return scope.references.Load().guidance
	}
	return nil
}

// observeInstructions runs under the shared session mutation lock to preserve
// publication order with inbox delivery and the next model step.
func (turn *promptExecution) observeInstructions(ctx context.Context) error {
	writer := turn.runtime.writer
	if turn.environment == "" {
		turn.environment = turn.runtime.instructionEnvironment(ctx, turn.row, turn.directory())
	}
	baseline, update, err := writer.sessions.ObserveV2Instructions(ctx, turn.row.ID, turn.environment, turn.referenceScope.referenceGuidance())
	if err != nil {
		return err
	}
	turn.instructionBaseline = baseline
	if update == nil {
		return nil
	}
	event := wireEvent{
		ID: update.ID, Created: update.Created, Type: "session.instructions.updated",
		Location: &sessionLocation{Directory: turn.directory()},
		Durable:  &eventSequence{AggregateID: turn.row.ID, Seq: update.Sequence, Version: 2},
		Data: struct {
			SessionID string            `json:"sessionID"`
			Delta     map[string]string `json:"delta"`
			Text      string            `json:"text,omitempty"`
		}{turn.row.ID, update.Delta, update.Text},
	}
	if update.Initial {
		event.Metadata = map[string]any{"instructions": map[string]bool{"initial": true}}
	}
	writer.events.publish(event)
	return nil
}

func (prompt *promptRuntime) instructionEnvironment(ctx context.Context, row session.ReadRow, directory string) string {
	resolved := worktree.Resolve(directory)
	root, knownCheckout := resolved, true
	if row.Path != "" {
		root, knownCheckout = strings.CutSuffix(resolved, string(filepath.Separator)+filepath.FromSlash(row.Path))
		if root == filepath.VolumeName(resolved) {
			root += string(filepath.Separator)
		}
	}
	git := "no"
	// The session subpath identifies its checkout root even when the project's
	// canonical path is another clone. Reuse it to avoid Git subprocesses per turn.
	if found, err := prompt.writer.projects.Get(ctx, row.ProjectID); err == nil && knownCheckout {
		if found.VCS != nil && *found.VCS == "git" {
			git = "yes"
		}
	} else {
		// Existing sessions may predate V2 discovery or use an older subpath.
		found := resolveLocationProject(ctx, resolved)
		root = found.Directory
		if found.VCS == "git" {
			git = "yes"
		}
	}
	platform := runtime.GOOS
	if platform == "windows" {
		platform = "win32"
	}
	return fmt.Sprintf(`<env>
  Working directory: %s
  Workspace root folder: %s
  Is directory a git repo: %s
  Platform: %s
  Prefer %s over generic system temporary directories such as /tmp; it is pre-created and approved for external access.
</env>`, directory, root, git, platform, prompt.temporaryDir)
}

var escapeInstructionUpdate = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func instructionSystemUpdate(text string) string {
	return "<system-update>\n" + escapeInstructionUpdate.Replace(text) + "\n</system-update>"
}
