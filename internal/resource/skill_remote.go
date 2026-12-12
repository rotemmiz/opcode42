package resource

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
)

const skillVersionFile = ".opencode-version"

type remoteSkill struct {
	Name    string   `json:"name"`
	Version *string  `json:"version"`
	Files   []string `json:"files"`
}

// V2SkillPuller shares downloads across locations that resolve the same source.
type V2SkillPuller struct {
	lifetime context.Context
	pending  singleflight.Group
	slots    *semaphore.Weighted
}

// NewV2SkillPuller bounds downloads to the daemon lifecycle.
func NewV2SkillPuller(lifetime context.Context) *V2SkillPuller {
	return &V2SkillPuller{lifetime: lifetime, slots: semaphore.NewWeighted(4)}
}

// Pull returns cached skill directories as well as any refresh error.
func (puller *V2SkillPuller) Pull(ctx context.Context, address string) ([]string, error) {
	if !strings.HasSuffix(address, "/") {
		address += "/"
	}
	result := puller.pending.DoChan(address, func() (any, error) {
		if err := puller.slots.Acquire(puller.lifetime, 1); err != nil {
			return nil, err
		}
		defer puller.slots.Release(1)
		ctx, cancel := context.WithTimeout(puller.lifetime, 20*time.Second)
		defer cancel()
		return pullRemoteSkills(ctx, address)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case pulled := <-result:
		roots, _ := pulled.Val.([]string)
		return roots, pulled.Err
	}
}

func pullRemoteSkills(ctx context.Context, address string) ([]string, error) {
	source, err := url.Parse(address)
	if err != nil || source.Host == "" || (source.Scheme != "http" && source.Scheme != "https") {
		return nil, errors.New("invalid skill source URL")
	}
	listing, err := readSkillIndex(ctx, source)
	if err != nil || len(listing) == 0 {
		return nil, err
	}
	cache, err := openSkillCache(address)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cache.Close() }()

	var roots []string
	var failure error
	for _, skill := range listing {
		if err := ctx.Err(); err != nil {
			return roots, errors.Join(failure, err)
		}
		if !skill.valid() {
			continue
		}
		base := source.ResolveReference(&url.URL{Path: skill.Name + "/"})
		if err := skill.update(ctx, cache, base); err != nil {
			failure = errors.Join(failure, fmt.Errorf("skill %q: %w", skill.Name, err))
		}
		for _, name := range []string{"SKILL.md", skill.Name + ".md"} {
			if file, err := cache.Stat(filepath.Join(skill.Name, name)); err == nil && file.Mode().IsRegular() {
				roots = append(roots, filepath.Join(cache.Name(), skill.Name))
				break
			}
		}
	}
	return roots, failure
}

func openSkillCache(address string) (*os.Root, error) {
	home := os.Getenv("XDG_CACHE_HOME")
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		home = filepath.Join(user, ".cache")
	}
	// Match the released daemon's cache path so installed skills can be reused.
	digest := sha1.Sum([]byte(address))
	directory, err := filepath.Abs(filepath.Join(home, "opencode", "skills", hex.EncodeToString(digest[:])))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	return os.OpenRoot(directory)
}

func readSkillIndex(ctx context.Context, source *url.URL) ([]remoteSkill, error) {
	index := source.ResolveReference(&url.URL{Path: "index.json"})
	body, err := requestSkillFile(ctx, index, "application/json")
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	const maxIndexBytes = 4 << 20
	data, err := io.ReadAll(io.LimitReader(body, maxIndexBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxIndexBytes {
		return nil, errors.New("skill index exceeds 4 MiB")
	}
	var result struct {
		Skills []remoteSkill `json:"skills"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	if result.Skills == nil {
		return nil, errors.New("skill index requires a skills array")
	}
	return result.Skills, nil
}

func (skill remoteSkill) valid() bool {
	if !validSkillSegment(skill.Name) || !filepath.IsLocal(skill.Name) {
		return false
	}
	if !slices.Contains(skill.Files, "SKILL.md") && !slices.Contains(skill.Files, skill.Name+".md") {
		return false
	}
	for _, file := range skill.Files {
		if !ValidV2SkillFile(file) || !filepath.IsLocal(filepath.FromSlash(file)) || file == skillVersionFile {
			return false
		}
	}
	return true
}

func (skill remoteSkill) update(ctx context.Context, cache *os.Root, base *url.URL) error {
	version, err := cache.ReadFile(filepath.Join(skill.Name, skillVersionFile))
	if skill.Version == nil || (err == nil && string(version) == *skill.Version) {
		if err := cache.MkdirAll(skill.Name, 0o700); err != nil {
			return err
		}
		var failure error
		for _, file := range skill.Files {
			failure = errors.Join(failure, downloadSkillFile(ctx, cache, base, skill.Name, file))
		}
		return failure
	}

	// A new version is installed only after every listed file is available.
	staged := ".pull-" + rand.Text()
	if err := cache.Mkdir(staged, 0o700); err != nil {
		return err
	}
	defer func() { _ = cache.RemoveAll(staged) }()
	for _, file := range skill.Files {
		if err := downloadSkillFile(ctx, cache, base, staged, file); err != nil {
			return err
		}
	}
	if err := cache.WriteFile(filepath.Join(staged, skillVersionFile), []byte(*skill.Version), 0o600); err != nil {
		return err
	}
	return replaceCachedSkill(cache, skill.Name, staged)
}

func replaceCachedSkill(cache *os.Root, name, staged string) error {
	backup := staged + "-old"
	previous := cache.Rename(name, backup)
	if previous != nil && !errors.Is(previous, os.ErrNotExist) {
		return previous
	}
	if err := cache.Rename(staged, name); err != nil {
		if previous == nil {
			return errors.Join(err, cache.Rename(backup, name))
		}
		return err
	}
	if previous == nil {
		_ = cache.RemoveAll(backup)
	}
	return nil
}

func downloadSkillFile(ctx context.Context, cache *os.Root, base *url.URL, directory, file string) error {
	target := filepath.Join(directory, filepath.FromSlash(file))
	if existing, err := cache.Stat(target); err == nil && existing.Mode().IsRegular() {
		return nil
	}
	resource, err := url.Parse(file)
	if err != nil {
		return err
	}
	body, err := requestSkillFile(ctx, base.ResolveReference(resource), "")
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	parent := filepath.Dir(target)
	if err := cache.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	temp := filepath.Join(parent, ".download-"+rand.Text())
	writer, err := cache.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = cache.Remove(temp) }()
	_, copyErr := io.Copy(writer, body)
	if err := errors.Join(copyErr, writer.Close()); err != nil {
		return err
	}
	return cache.Rename(temp, target)
}

var skillHTTPClient = &http.Client{
	Timeout: 5 * time.Second,
	CheckRedirect: func(request *http.Request, via []*http.Request) error {
		origin := via[0].URL
		if len(via) >= 10 || request.URL.Scheme != origin.Scheme || request.URL.Host != origin.Host {
			return http.ErrUseLastResponse
		}
		return nil
	},
}

func requestSkillFile(ctx context.Context, endpoint *url.URL, accept string) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	if accept != "" {
		request.Header.Set("Accept", accept)
	}
	for attempt := 0; ; attempt++ {
		resp, err := skillHTTPClient.Do(request)
		if err == nil {
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return resp.Body, nil
			}
			_ = resp.Body.Close()
			err = fmt.Errorf("skill download returned HTTP %d", resp.StatusCode)
			if resp.StatusCode < 500 && resp.StatusCode != 408 && resp.StatusCode != 429 {
				return nil, err
			}
		}
		if attempt == 2 {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After((200 * time.Millisecond) << attempt):
		}
	}
}
