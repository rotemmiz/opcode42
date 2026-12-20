package serverv2

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDeriveShellPermissionsPinned(t *testing.T) {
	workspace := t.TempDir()
	subdirectory := filepath.Join(workspace, "subdirectory")
	if err := os.Mkdir(subdirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		command   string
		cwd       string
		resources []string
		save      []string
	}{
		{`sleep 8; printf 'fixture\n'`, workspace, []string{`sleep 8`, `printf 'fixture\n'`}, []string{`sleep *`, `printf *`}},
		{`git status`, workspace, []string{`git status`}, []string{`git status *`}},
		{`printf 'fixture\n' | cat`, workspace, []string{`printf 'fixture\n'`, `cat`}, []string{`printf *`, `cat *`}},
		{`printf 'fixture\n' > harmless.txt`, workspace, []string{`printf 'fixture\n' > harmless.txt`}, []string{`printf *`}},
		{`pwd`, subdirectory, []string{`pwd`}, []string{`pwd *`}},
		{`cd subdirectory && pwd`, workspace, []string{`pwd`}, []string{`pwd *`}},
	} {
		t.Run(test.command, func(t *testing.T) {
			for _, shell := range []string{"/bin/sh", "/bin/bash", "/bin/zsh"} {
				resources, save, external, err := deriveShellPermissions(test.command, workspace, test.cwd, shell)
				if err != nil || !slices.Equal(resources, test.resources) || !slices.Equal(save, test.save) || len(external) != 0 {
					t.Errorf("%s: resources = %q, save = %q, external = %q, err = %v", shell, resources, save, external, err)
				}
			}
		})
	}
}

func TestDeriveShellPermissionsNestedCommands(t *testing.T) {
	workspace := t.TempDir()
	const statement = `printf '%s' "$(pwd; git status)" | cat`
	resources, save, external, err := deriveShellPermissions(statement, workspace, workspace, "/bin/bash")
	wantResources := []string{`printf '%s' "$(pwd; git status)"`, `pwd`, `git status`, `cat`}
	wantSave := []string{`printf *`, `pwd *`, `git status *`, `cat *`}
	if err != nil || !slices.Equal(resources, wantResources) || !slices.Equal(save, wantSave) || len(external) != 0 {
		t.Fatalf("resources = %q, save = %q, external = %q, err = %v", resources, save, external, err)
	}
	policy := configuredPermission{rules: []permissionRule{
		{Action: "shell", Resource: "*", Effect: permissionAllow},
		{Action: "shell", Resource: "git status *", Effect: permissionDeny},
	}}
	decision, _, _ := policy.evaluate(permissionInput{Action: "shell", Resources: resources, Save: &save}, nil)
	if decision.Effect != permissionDeny {
		t.Fatalf("nested restricted command escaped its permission rule: %v", decision)
	}
}

func TestDeriveShellPermissionsExternalBoundaries(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	outside, err := filepath.EvalSymlinks(outside)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workspace, "linked")); err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.ToSlash(filepath.Join(outside, "*"))}
	for _, test := range []struct {
		command string
		cwd     string
	}{
		{`pwd`, outside},
		{`pwd`, filepath.Join(workspace, "linked")},
		{`cd linked && pwd`, workspace},
		{`printf '%s' example > 'linked/new file'`, workspace},
		{`cat < linked/unseen`, workspace},
	} {
		_, _, external, err := deriveShellPermissions(test.command, workspace, test.cwd, "/bin/sh")
		if err != nil || !slices.Equal(external, want) {
			t.Errorf("%q: external = %q, want %q, err = %v", test.command, external, want, err)
		}
	}
}

func TestDeriveShellPermissionsRejectsOpaqueCommands(t *testing.T) {
	workspace := t.TempDir()
	for _, command := range []string{
		`printf '%s' first; "$PROGRAM"`,
		`printf '%s' "$("$PROGRAM")"`,
		`printf '%s' one > "$TARGET"`,
		`git "$SUBCOMMAND"`,
		`eval 'true'`,
		`command sh -c 'true'`,
		`cd "$NEXT_DIRECTORY"; pwd`,
		`printf -v name '%s' value`,
		`printf '%s' "${PATH:=/bin}"`,
		`work() { pwd; }; work`,
		`printf '%s' "unterminated`,
	} {
		resources, save, external, err := deriveShellPermissions(command, workspace, workspace, "/bin/bash")
		if err == nil || resources != nil || save != nil || external != nil {
			t.Errorf("%q: partial authorization on failure: resources = %q, save = %q, external = %q, err = %v", command, resources, save, external, err)
		}
	}
}
