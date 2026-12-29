//go:build unix

package resource

import (
	"crypto/sha256"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReferenceCacheRefreshKeepsTrackedBranchesSeparate(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	const remote = "https://reference.invalid/team/source.git"
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		if _, err := referenceGit(ctx, source, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	commit := func(contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(source, "fixture.txt"), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "fixture.txt")
		git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", contents)
	}
	local := (&url.URL{Scheme: "file", Path: source}).String()
	git("config", "--global", "url."+local+".insteadOf", remote)
	git("init", "-qb", "main")
	commit("main before")
	git("checkout", "-qb", "feature/topic")
	commit("feature before")
	git("checkout", "-q", "main")

	cache := NewReferenceCache(ctx)
	main, mainOK := parseReferenceRepository(remote, "")
	feature, featureOK := parseReferenceRepository(remote, "feature/topic")
	if !mainOK || !featureOK {
		t.Fatal("fixture repository could not be parsed")
	}
	check := func(repository ReferenceRepository, expected string) {
		t.Helper()
		if err := cache.Ensure(ctx, repository); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(cache.Directory, repository.key, "fixture.txt")
		if got, err := os.ReadFile(path); err != nil || string(got) != expected {
			t.Fatalf("reference %q = %q, %v, want %q", repository.branch, got, err, expected)
		}
	}
	check(main, "main before")
	check(feature, "feature before")
	commit("main after")
	git("checkout", "-q", "feature/topic")
	commit("feature after")
	check(main, "main before")
	check(feature, "feature before")

	stamp := filepath.Join(filepath.Dir(cache.Directory), "opcode42-reference-refresh",
		fmt.Sprintf("%x", sha256.Sum256([]byte(feature.key))))
	old := time.Now().Add(-referenceRefreshInterval - time.Hour)
	if err := os.Chtimes(stamp, old, old); err != nil {
		t.Fatal(err)
	}
	// A new cache instance observes the same on-disk retry interval.
	cache = NewReferenceCache(ctx)
	check(feature, "feature after")
	check(main, "main before")
}
