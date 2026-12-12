package serverv2

import (
	"strings"
	"testing"
)

func TestVCSDiffPatchChunksFollowPaths(t *testing.T) {
	listed := []vcsGitItem{{File: "removed before patch"}, {File: "retained.txt"}, {File: "tabs\tname"}}
	retained := "diff --git a/retained.txt b/retained.txt\n--- a/retained.txt\n+++ b/retained.txt\n@@\n-previous\n+current\n"
	newlyChanged := "diff --git a/new.txt b/new.txt\n--- a/new.txt\n+++ b/new.txt\n@@\n+new\n"
	quoted := "diff --git \"a/tabs\\tname\" \"b/tabs\\tname\"\nBinary files differ\n"

	patches := vcsGitPatchChunks(newlyChanged+retained+quoted, listed, false)
	if len(patches) != 2 || patches["retained.txt"] != retained || patches["tabs\tname"] != quoted {
		t.Fatalf("patches lost or mislabeled: %v", patches)
	}
	partial := strings.TrimSuffix(quoted, "differ\n")
	patches = vcsGitPatchChunks(retained+partial, listed, true)
	if len(patches) != 1 || patches["retained.txt"] != retained {
		t.Fatalf("truncation lost a complete patch or retained an incomplete patch: %v", patches)
	}
}
