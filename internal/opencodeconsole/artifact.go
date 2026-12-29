package opencodeconsole

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"golang.org/x/sync/errgroup"
	"golang.org/x/text/encoding/unicode"
)

const artifactAPI = "/api/artifacts"

var (
	artifactSlugSeparator = regexp.MustCompile(`[^a-z0-9-]+`)
	artifactSlugDashes    = regexp.MustCompile(`-+`)
)

// ArtifactSlug derives the Console publication name at creation time.
func ArtifactSlug(title, id string) string {
	slug := artifactSlugSeparator.ReplaceAllString(strings.ToLower(title), "-")
	slug = strings.Trim(artifactSlugDashes.ReplaceAllString(slug, "-"), "-")
	slug = strings.TrimRight(slug[:min(47, len(slug))], "-")
	if slug == "" {
		slug = "artifact"
	}
	return slug + "-" + strings.ToLower(id[max(0, len(id)-6):])
}

// PublishArtifact uploads the missing digests and publishes their manifest.
func (c Credential) PublishArtifact(ctx context.Context, slug, title string, files map[string]string, replace bool) (string, error) {
	type fileRef struct {
		Path   string `json:"path"`
		Digest string `json:"sha256"`
	}
	type preparedFile struct {
		fileRef
		Bytes int `json:"bytes"`
	}
	inventory := make([]preparedFile, 0, len(files))
	manifest := make([]fileRef, 0, len(files))
	byDigest := make(map[string]string, len(files))
	for _, path := range slices.Sorted(maps.Keys(files)) {
		content := files[path]
		hash := sha256.Sum256([]byte(content))
		digest := hex.EncodeToString(hash[:])
		ref := fileRef{Path: path, Digest: digest}
		inventory = append(inventory, preparedFile{ref, len(content)})
		manifest = append(manifest, ref)
		byDigest[digest] = content
	}
	prepare := struct {
		Slug    string         `json:"slug"`
		Files   []preparedFile `json:"files"`
		Replace bool           `json:"replace,omitempty"`
	}{slug, inventory, replace}
	var plan struct{ Missing []string }
	if err := c.artifactRequest(ctx, http.MethodPost, artifactAPI+"/prepare", slug, prepare, &plan); err != nil {
		return "", err
	}
	if plan.Missing == nil {
		return "", errors.New("invalid OpenCode Console artifact upload plan")
	}
	group, uploadCtx := errgroup.WithContext(ctx)
	group.SetLimit(4)
	for _, digest := range plan.Missing {
		if content, ok := byDigest[digest]; ok {
			delete(byDigest, digest)
			group.Go(func() error {
				return c.artifactRequest(uploadCtx, http.MethodPut, artifactAPI+"/blobs/"+digest, slug, []byte(content), nil)
			})
		}
	}
	if err := group.Wait(); err != nil {
		return "", err
	}
	titleUnits := utf16.Encode([]rune(title))
	publish := struct {
		Title   string    `json:"title"`
		Files   []fileRef `json:"files"`
		Replace bool      `json:"replace,omitempty"`
	}{strings.TrimSpace(string(utf16.Decode(titleUnits[:min(200, len(titleUnits))]))), manifest, replace}
	var result struct{ URL *string }
	if err := c.artifactRequest(ctx, http.MethodPut, artifactAPI+"/"+url.PathEscape(slug), slug, publish, &result); err != nil {
		return "", err
	}
	if result.URL == nil {
		return "", errors.New("OpenCode Console omitted the artifact URL")
	}
	return *result.URL, nil
}

// ReadArtifact loads the files of one published revision, reusing inline text.
func (c Credential) ReadArtifact(ctx context.Context, slug string) (map[string]string, error) {
	route := artifactAPI + "/" + url.PathEscape(slug)
	var listing struct {
		Revision *int64
		Files    []struct {
			Path   string
			Digest string `json:"sha256"`
			Text   *string
		}
	}
	if err := c.artifactRequest(ctx, http.MethodGet, route+"/files", slug, nil, &listing); err != nil {
		return nil, err
	}
	if listing.Revision == nil || listing.Files == nil {
		return nil, errors.New("invalid OpenCode Console artifact file listing")
	}
	output := make([]string, len(listing.Files))
	group, fetchCtx := errgroup.WithContext(ctx)
	group.SetLimit(4)
	for index, file := range listing.Files {
		if file.Text != nil {
			output[index] = *file.Text
			continue
		}
		group.Go(func() error {
			var content bytes.Buffer
			endpoint := fmt.Sprintf("%s/blobs/%s?revision=%d", route, url.PathEscape(file.Digest), *listing.Revision)
			if err := c.artifactRequest(fetchCtx, http.MethodGet, endpoint, slug, nil, &content); err != nil {
				return err
			}
			output[index], _ = unicode.UTF8.NewDecoder().String(content.String())
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	files := make(map[string]string, len(output))
	for index, content := range output {
		files[listing.Files[index].Path] = strings.TrimPrefix(content, "\ufeff")
	}
	return files, nil
}

// DeleteArtifact removes a Console publication. An already removed slug is accepted.
func (c Credential) DeleteArtifact(ctx context.Context, slug string) error {
	return c.artifactRequest(ctx, http.MethodDelete, artifactAPI+"/"+url.PathEscape(slug), slug, nil, nil)
}

func (c Credential) artifactRequest(ctx context.Context, method, route, slug string, input, output any) error {
	server, err := c.server()
	if err != nil {
		return err
	}
	var body io.Reader
	raw, binary := input.([]byte)
	if binary {
		body = bytes.NewReader(raw)
	} else if input != nil {
		wire, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(wire)
	}
	req, err := request(ctx, method, server+route, body)
	if err != nil {
		return err
	}
	if binary {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	c.authorize(req, "X-Org-Id")
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if method == http.MethodDelete && response.StatusCode == http.StatusNotFound {
		return nil
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var problem struct{ Message, Owner *string }
		_ = decodeJSON(response, &problem)
		switch {
		case problem.Owner != nil:
			return fmt.Errorf("%s already shared an OpenCode Console artifact named %s; give this one another title", *problem.Owner, slug)
		case response.StatusCode == http.StatusNotFound && method == http.MethodGet:
			return fmt.Errorf("OpenCode Console has no artifact named %s", slug)
		case response.StatusCode == http.StatusNotFound:
			const disabled = "Artifacts are off for this OpenCode Console workspace"
			return errors.New(disabled) //nolint:staticcheck // Keep the released provider refusal message.
		case problem.Message != nil:
			return errors.New(*problem.Message)
		default:
			return fmt.Errorf("OpenCode Console answered %d", response.StatusCode)
		}
	}
	switch target := output.(type) {
	case nil:
		return nil
	case *bytes.Buffer:
		_, err := io.Copy(target, response.Body)
		return err
	default:
		return decodeJSON(response, output)
	}
}
