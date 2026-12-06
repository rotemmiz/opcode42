package v2

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Worktree describes a server-side worktree for a project.
type Worktree struct {
	Directory string `json:"directory"`
	Strategy  string `json:"strategy"`
}

// Worktrees lists the native worktrees owned by a project.
func (c *Client) Worktrees(ctx context.Context, project string) ([]Worktree, error) {
	if err := validateID(project); err != nil {
		return nil, err
	}
	var worktrees []Worktree
	query := url.Values{"projectID": {project}}
	err := c.json(ctx, http.MethodGet, query, nil, &worktrees, "api", "worktree")
	return worktrees, err
}

// Command is a named workspace command.
type Command struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Commands lists the command catalog for a location.
func (c *Client) Commands(ctx context.Context, directory string) ([]Command, error) {
	var response envelope[[]Command]
	err := c.json(ctx, http.MethodGet, locationQuery(directory), nil, &response, "api", "command")
	return response.Data, err
}

// RunCommand admits a named workspace command in its owning session.
func (c *Client) RunCommand(ctx context.Context, session, name, text string, attachments []PromptFile) error {
	if err := validateID(session); err != nil {
		return err
	}
	body := struct {
		Name  string       `json:"name"`
		Text  string       `json:"text"`
		Files []PromptFile `json:"files,omitempty"`
	}{name, text, attachments}
	return c.noContent(ctx, http.MethodPost, body, "api", "session", session, "command")
}

// FileMatch is a location-relative path from workspace search.
type FileMatch struct {
	Path string `json:"path"`
	Type string `json:"type"`
}

// FindFiles queries workspace files using the resolved native location.
func (c *Client) FindFiles(ctx context.Context, directory, text string, limit int) ([]FileMatch, error) {
	var response envelope[[]FileMatch]
	query := locationQuery(directory)
	query.Set("query", text)
	query.Set("type", "file")
	setLimit(query, limit)
	err := c.json(ctx, http.MethodGet, query, nil, &response, "api", "fs", "find")
	return response.Data, err
}

// ReadFile retrieves at most maxBytes plus a truncation indicator from a scoped file.
func (c *Client) ReadFile(ctx context.Context, directory, relative string, maxBytes int64) ([]byte, bool, error) {
	if maxBytes < 1 || maxBytes > maxJSONResponse {
		return nil, false, errors.New("invalid workspace preview size")
	}
	segments := []string{"api", "fs", "read"}
	for _, segment := range strings.Split(relative, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return nil, false, errors.New("expected a location-relative file path")
		}
		segments = append(segments, segment)
	}
	req, err := c.request(ctx, http.MethodGet, locationQuery(directory), nil, segments...)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Range", "bytes=0-"+strconv.FormatInt(maxBytes, 10))
	response, err := c.rest.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusRequestedRangeNotSatisfiable && response.Header.Get("Content-Range") == "bytes */0" {
		return nil, false, nil
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
		return nil, false, readHTTPError(response)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > maxBytes {
		return data[:maxBytes], true, nil
	}
	return data, false, nil
}

// FileDiff is a working-tree or turn change represented as a unified patch.
type FileDiff struct {
	File      string `json:"file"`
	Patch     string `json:"patch"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Status    string `json:"status"`
	More      bool   `json:"more"`
}

// WorkspaceDiff reads changes including untracked files in the requested workspace.
func (c *Client) WorkspaceDiff(ctx context.Context, directory string) ([]FileDiff, error) {
	var response envelope[[]FileDiff]
	query := locationQuery(directory)
	query.Set("mode", "working")
	query.Set("untracked", "files")
	err := c.json(ctx, http.MethodGet, query, nil, &response, "api", "vcs", "diff")
	return response.Data, err
}

// SessionDiff reads durable file changes, optionally beginning at a user turn.
func (c *Client) SessionDiff(ctx context.Context, session, from string) ([]FileDiff, error) {
	var response envelope[[]FileDiff]
	if err := validateID(session); err != nil {
		return nil, err
	}
	query := locationQuery("")
	setString(query, "from", from)
	err := c.json(ctx, http.MethodGet, query, nil, &response, "api", "session", session, "diff")
	return response.Data, err
}

// SessionRevert describes a staged, reversible edit to a transcript and files.
type SessionRevert struct {
	MessageID string     `json:"messageID"`
	Files     []FileDiff `json:"files"`
}

// StageRevert stages a revert before a user message without deleting history.
func (c *Client) StageRevert(ctx context.Context, session, message string, files bool) (SessionRevert, error) {
	var response envelope[SessionRevert]
	if err := validateID(session); err != nil {
		return response.Data, err
	}
	if err := validateID(message); err != nil {
		return response.Data, err
	}
	body := struct {
		MessageID string `json:"messageID"`
		Files     bool   `json:"files"`
	}{message, files}
	err := c.json(ctx, http.MethodPost, nil, body, &response, "api", "session", session, "revert", "stage")
	return response.Data, err
}

// ClearRevert abandons a staged revert and restores any staged file changes.
func (c *Client) ClearRevert(ctx context.Context, session string) error {
	if err := validateID(session); err != nil {
		return err
	}
	return c.noContent(ctx, http.MethodDelete, nil, "api", "session", session, "revert")
}

// CommitRevert applies the staged revert and removes the abandoned turns.
func (c *Client) CommitRevert(ctx context.Context, session string) error {
	if err := validateID(session); err != nil {
		return err
	}
	return c.noContent(ctx, http.MethodPost, nil, "api", "session", session, "revert", "commit")
}
