package serverv2

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

const (
	maxShellPermissionInput = 64 << 10
	maxShellPermissionDepth = 64
	maxShellPermissionDirs  = 64
)

// deriveShellPermissions separates each syntactic command and its save rule
// from directory authorization. An opaque construct supplies no partial grants.
func deriveShellPermissions(command, directory, cwd, shell string) (resources, save, external []string, err error) {
	if len(command) > maxShellPermissionInput {
		return nil, nil, nil, errors.New("shell command exceeds the permission analysis limit")
	}
	var dialect syntax.LangVariant
	switch filepath.Base(shell) {
	case "bash":
		dialect = syntax.LangBash
	case "zsh":
		dialect = syntax.LangZsh
	case "sh", "dash", "ash":
		dialect = syntax.LangPOSIX
	default:
		return nil, nil, nil, fmt.Errorf("shell permission analysis does not support %q", filepath.Base(shell))
	}
	file, err := syntax.NewParser(syntax.Variant(dialect)).Parse(strings.NewReader(command), "")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("parse shell command for permission: %w", err)
	}
	root, err := shellPermissionPath("", directory)
	if err != nil {
		return nil, nil, nil, err
	}
	working, err := shellPermissionPath(root, cwd)
	if err != nil {
		return nil, nil, nil, err
	}
	scan := shellPermissionScan{source: command, root: root, dialect: dialect}
	scan.addExternal(working)
	if _, err := scan.list(file.Stmts, []string{working}, 0); err != nil {
		return nil, nil, nil, err
	}
	return scan.resources, scan.save, scan.external, nil
}

type shellPermissionScan struct {
	source    string
	root      string
	dialect   syntax.LangVariant
	resources []string
	save      []string
	external  []string
}

func (scan *shellPermissionScan) list(stmts []*syntax.Stmt, dirs []string, depth int) ([]string, error) {
	for _, stmt := range stmts {
		next, err := scan.statement(stmt, dirs, depth)
		if err != nil {
			return nil, err
		}
		dirs = next
	}
	return dirs, nil
}

func (scan *shellPermissionScan) statement(stmt *syntax.Stmt, dirs []string, depth int) ([]string, error) {
	if depth >= maxShellPermissionDepth {
		return nil, errors.New("shell command nesting exceeds the permission analysis limit")
	}
	begins, ends := stmt.Pos(), stmt.Pos()
	if stmt.Cmd != nil {
		ends = stmt.Cmd.End()
		if stmt.Negated {
			begins = stmt.Cmd.Pos()
		}
	}
	for _, redirect := range stmt.Redirs {
		if begins.After(redirect.Pos()) {
			begins = redirect.Pos()
		}
		if redirect.End().After(ends) {
			ends = redirect.End()
		}
	}
	resource := scan.text(begins, ends)
	var next []string
	var err error
	switch command := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		next, err = scan.call(command, resource, len(stmt.Redirs) > 0, dirs, depth)
	case *syntax.DeclClause:
		for _, assignment := range command.Args {
			if assignment.Name == nil || isShellVariableSensitive(assignment.Name.Value) ||
				assignment.Append || assignment.Index != nil || assignment.Array != nil ||
				(command.Variant.Value != "export" && command.Variant.Value != "readonly") {
				return nil, errors.New("opaque shell declaration")
			}
		}
		if len(stmt.Redirs) > 0 {
			scan.addCommand(resource, command.Variant.Value+" *")
		}
		next, err = dirs, scan.expansions(command, dirs, depth)
	case nil:
		if len(stmt.Redirs) > 0 {
			scan.addCommand(resource, scan.redirectRule(stmt.Redirs[0]))
		}
		next = dirs
	default:
		if len(stmt.Redirs) > 0 {
			return nil, errors.New("redirection of a compound shell command is opaque")
		}
		next, err = scan.compound(command, dirs, depth)
	}
	if err != nil {
		return nil, err
	}
	for _, redirect := range stmt.Redirs {
		if err := scan.redirect(redirect, dirs, depth); err != nil {
			return nil, err
		}
	}
	if stmt.Background || stmt.Coprocess || stmt.Disown {
		return dirs, nil
	}
	return next, nil
}

func (scan *shellPermissionScan) compound(command syntax.Command, dirs []string, depth int) ([]string, error) {
	switch command := command.(type) {
	case *syntax.BinaryCmd:
		left, err := scan.statement(command.X, dirs, depth+1)
		if err != nil {
			return nil, err
		}
		if command.Op == syntax.Pipe || command.Op == syntax.PipeAll {
			left = dirs
		}
		right, err := scan.statement(command.Y, left, depth+1)
		if err != nil {
			return nil, err
		}
		return mergeShellDirs(left, right)
	case *syntax.Subshell:
		_, err := scan.list(command.Stmts, dirs, depth+1)
		return dirs, err
	case *syntax.Block:
		return scan.list(command.Stmts, dirs, depth+1)
	case *syntax.IfClause:
		return scan.branch(command, dirs, depth+1)
	case *syntax.TimeClause:
		if command.Stmt != nil {
			return scan.statement(command.Stmt, dirs, depth+1)
		}
		return dirs, nil
	case *syntax.CoprocClause:
		_, err := scan.statement(command.Stmt, dirs, depth+1)
		return dirs, err
	default:
		return nil, fmt.Errorf("unsupported shell construct at %s", command.Pos())
	}
}

func (scan *shellPermissionScan) branch(branch *syntax.IfClause, dirs []string, depth int) ([]string, error) {
	if depth >= maxShellPermissionDepth {
		return nil, errors.New("shell conditional nesting exceeds the permission analysis limit")
	}
	condition, err := scan.list(branch.Cond, dirs, depth)
	if err != nil {
		return nil, err
	}
	yes, err := scan.list(branch.Then, condition, depth)
	if err != nil {
		return nil, err
	}
	if branch.Else == nil {
		return mergeShellDirs(yes, condition)
	}
	no, err := scan.branch(branch.Else, condition, depth+1)
	if err != nil {
		return nil, err
	}
	return mergeShellDirs(yes, no)
}

func (scan *shellPermissionScan) call(command *syntax.CallExpr, resource string, redirected bool, dirs []string, depth int) ([]string, error) {
	for _, assignment := range command.Assigns {
		if assignment.Index != nil || assignment.Array != nil || isShellVariableSensitive(assignment.Name.Value) {
			return nil, errors.New("opaque shell assignment")
		}
	}
	if len(command.Args) == 0 {
		if redirected {
			scan.addCommand(resource, resource+" *")
		}
		return dirs, scan.expansions(command, dirs, depth)
	}

	// Wrapper builtins only run their next literal command. Keep the outer
	// resource as well as the delegated one so both permission rules apply.
	head := 0
	name, err := scan.commandName(command.Args[head], dirs)
	if err != nil {
		return nil, err
	}
	for name == "builtin" || name == "command" {
		target := head + 1
		if target == len(command.Args) {
			scan.addCommand(resource, scan.rule(command.Args))
			return dirs, scan.expansions(command, dirs, depth)
		}
		option, isolated := literalShellWord(command.Args[target])
		if isolated && option == "--" {
			target++
		}
		if isolated && name == "command" && (option == "-v" || option == "-V") {
			scan.addCommand(resource, scan.rule(command.Args))
			return dirs, scan.expansions(command, dirs, depth)
		}
		if target == len(command.Args) || isolated && strings.HasPrefix(option, "-") && option != "--" {
			return nil, fmt.Errorf("unsupported shell wrapper options for %q", name)
		}
		head = target
		name, err = scan.commandName(command.Args[head], dirs)
		if err != nil {
			return nil, err
		}
	}
	if isOpaqueShellCommand(filepath.Base(name)) {
		return nil, fmt.Errorf("opaque shell command %q", name)
	}
	if name == "printf" && head+1 < len(command.Args) {
		option, literal := literalShellWord(command.Args[head+1])
		if !literal || strings.HasPrefix(option, "-v") {
			return nil, errors.New("opaque shell printf binding")
		}
	}
	if !scan.staticPrefix(command.Args[head:]) {
		return nil, fmt.Errorf("opaque shell subcommand for %q", name)
	}

	next := dirs
	builtinDir := name == "cd" || name == "chdir" || name == "pushd"
	if builtinDir {
		next, err = scan.changeDirectory(command.Args[head+1:], dirs)
		if err != nil {
			return nil, err
		}
	}
	decl := scan.dialect == syntax.LangPOSIX && (name == "export" || name == "readonly")
	if decl {
		for _, operand := range command.Args[head+1:] {
			// A literal variable name and the prefix of a scalar assignment are
			// both available before inspecting the value's substitutions.
			src := scan.text(operand.Pos(), operand.End())
			variable, _, _ := strings.Cut(src, "=")
			if !syntax.ValidName(variable) || isShellVariableSensitive(variable) {
				return nil, errors.New("opaque shell declaration")
			}
		}
	}
	if redirected || head > 0 || !builtinDir && !decl {
		scan.addCommand(resource, scan.rule(command.Args))
	}
	if head > 0 && !builtinDir && !decl {
		inner := scan.text(command.Args[head].Pos(), command.End())
		scan.addCommand(inner, scan.rule(command.Args[head:]))
	}
	return next, scan.expansions(command, dirs, depth)
}

func (scan *shellPermissionScan) commandName(word *syntax.Word, dirs []string) (string, error) {
	name, err := staticShellPath(word)
	if err != nil {
		return "", errors.New("opaque shell executable")
	}
	if !strings.ContainsRune(name, filepath.Separator) && name != scan.text(word.Pos(), word.End()) {
		return "", errors.New("indirect spelling of a shell executable is opaque")
	}
	if strings.ContainsRune(name, filepath.Separator) {
		for _, base := range dirs {
			program, err := shellPermissionPath(base, name)
			if err != nil {
				return "", err
			}
			scan.addExternal(filepath.Dir(program))
			if isOpaqueShellCommand(filepath.Base(program)) {
				return "", fmt.Errorf("opaque shell executable %q", name)
			}
		}
	}
	return name, nil
}

func (scan *shellPermissionScan) expansions(node syntax.Node, dirs []string, depth int) error {
	var err error
	syntax.Walk(node, func(node syntax.Node) bool {
		if err != nil {
			return false
		}
		switch node := node.(type) {
		case *syntax.CmdSubst:
			if node.TempFile || node.ReplyVar {
				err = errors.New("opaque shell substitution shares its caller's state")
				return false
			}
			_, err = scan.list(node.Stmts, dirs, depth+1)
			return false
		case *syntax.ProcSubst:
			_, err = scan.list(node.Stmts, dirs, depth+1)
			return false
		case *syntax.ArithmExp, *syntax.ExtGlob, *syntax.BraceExp:
			err = errors.New("opaque shell expansion")
			return false
		case *syntax.ParamExp:
			setsVariable := node.Exp != nil && (node.Exp.Op == syntax.AssignUnset || node.Exp.Op == syntax.AssignUnsetOrNull)
			if node.Excl || node.Index != nil || node.Flags != nil || node.Slice != nil || node.NestedParam != nil || len(node.Modifiers) != 0 ||
				setsVariable && (node.Param == nil || isShellVariableSensitive(node.Param.Value)) {
				err = errors.New("opaque shell parameter expansion")
				return false
			}
		case *syntax.Word:
			if scan.dialect == syntax.LangZsh {
				for _, part := range node.Parts {
					if lit, ok := part.(*syntax.Lit); ok && strings.ContainsAny(lit.Value, "()") {
						err = errors.New("opaque zsh word expansion")
						return false
					}
				}
			}
		}
		return true
	})
	return err
}

func (scan *shellPermissionScan) changeDirectory(args []*syntax.Word, dirs []string) ([]string, error) {
	var target *syntax.Word
	var optionsEnded bool
	for _, word := range args {
		value, ok := literalShellWord(word)
		if !optionsEnded && ok && strings.HasPrefix(value, "-") {
			switch value {
			case "--":
				optionsEnded = true
			case "-L", "-P", "-e":
			default:
				return nil, errors.New("opaque shell directory option")
			}
			continue
		}
		if target != nil {
			return nil, errors.New("opaque shell directory change with multiple operands")
		}
		target = word
	}
	if target == nil {
		return nil, errors.New("opaque shell directory change without a static operand")
	}
	name, err := staticShellPath(target)
	if err != nil || name == "-" || strings.HasPrefix(name, "+") {
		return nil, errors.New("opaque shell directory change")
	}
	// CDPATH can redirect relative operands away from the requested directory.
	// Explicit dot-prefixed paths and absolute paths bypass that search.
	if os.Getenv("CDPATH") != "" && !filepath.IsAbs(name) && !strings.HasPrefix(name, "./") && !strings.HasPrefix(name, "../") {
		return nil, errors.New("CDPATH makes the shell directory change opaque")
	}
	var destinations []string
	for _, base := range dirs {
		physical, err := shellPermissionPath(base, name)
		if err != nil {
			return nil, err
		}
		// Default cd can resolve parent components against the shell's logical
		// PWD while cd -P follows the physical hierarchy. Authorize both and
		// preserve their spellings for later relative directory changes.
		logicalName := resolveLocationPath(base, name)
		logical, err := shellPermissionPath("", logicalName)
		if err != nil {
			return nil, err
		}
		scan.addExternal(physical)
		scan.addExternal(logical)
		destinations = append(destinations, physical, logicalName)
	}
	// Both success and failure are possible. Keep either cwd for later path
	// checks, including across conditionals or a directory disappearing.
	return mergeShellDirs(dirs, destinations)
}

func (scan *shellPermissionScan) redirect(redirect *syntax.Redirect, dirs []string, depth int) error {
	if redirect.N != nil && !shellFileDescriptor(redirect.N.Value) {
		return errors.New("opaque shell redirection binding")
	}
	if err := scan.expansions(redirect, dirs, depth); err != nil {
		return err
	}
	switch redirect.Op {
	case syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc:
		return nil
	}
	if len(redirect.Word.Parts) == 1 {
		if _, nested := redirect.Word.Parts[0].(*syntax.ProcSubst); nested {
			return nil // Its commands were authorized independently above.
		}
	}
	path, err := staticShellPath(redirect.Word)
	if err != nil {
		return errors.New("opaque file redirection in shell command")
	}
	if redirect.Op == syntax.DplIn || redirect.Op == syntax.DplOut {
		fd := strings.TrimSuffix(path, "-")
		if path == "-" || shellFileDescriptor(fd) {
			return nil // File-descriptor duplication, move or close.
		}
	}
	for _, base := range dirs {
		absolute, err := shellPermissionPath(base, path)
		if err != nil {
			return err
		}
		if absolute != "/dev/null" {
			scan.addExternal(filepath.Dir(absolute))
		}
	}
	return nil
}

func shellFileDescriptor(value string) bool {
	return value != "" && strings.IndexFunc(value, func(ch rune) bool { return ch < '0' || ch > '9' }) == -1
}

func (scan *shellPermissionScan) redirectRule(redirect *syntax.Redirect) string {
	head := scan.text(redirect.Pos(), redirect.Word.Pos())
	return strings.TrimRight(head, " \t\n") + " *"
}

func (scan *shellPermissionScan) text(start, end syntax.Pos) string {
	return strings.TrimSpace(scan.source[start.Offset():end.Offset()])
}

func (scan *shellPermissionScan) addCommand(resource, rule string) {
	scan.resources = append(scan.resources, resource)
	scan.save = append(scan.save, rule)
}

func (scan *shellPermissionScan) addExternal(directory string) {
	relative, err := filepath.Rel(scan.root, directory)
	if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return
	}
	pattern := filepath.ToSlash(filepath.Join(directory, "*"))
	if !slices.Contains(scan.external, pattern) {
		scan.external = append(scan.external, pattern)
	}
}

func mergeShellDirs(left, right []string) ([]string, error) {
	merged := slices.Clone(left)
	for _, path := range right {
		if !slices.Contains(merged, path) {
			merged = append(merged, path)
		}
	}
	if len(merged) > maxShellPermissionDirs {
		return nil, errors.New("shell working directory analysis has too many alternatives")
	}
	return merged, nil
}

// Follow existing symlinks one component at a time. A new file can still be
// authorized from its nearest existing parent, including a symlinked parent.
func shellPermissionPath(base, value string) (string, error) {
	if filepath.IsAbs(value) {
		base = filepath.VolumeName(value) + string(filepath.Separator)
		value = strings.TrimPrefix(value, filepath.VolumeName(value))
	} else {
		if !filepath.IsAbs(base) {
			return "", errors.New("shell permission requires an absolute working directory")
		}
		var err error
		base, err = shellPermissionPath("", base)
		if err != nil {
			return "", err
		}
	}
	for component := range strings.SplitSeq(filepath.ToSlash(value), "/") {
		switch component {
		case "", ".":
			continue
		case "..":
			base = filepath.Dir(base)
		default:
			candidate := filepath.Join(base, component)
			info, err := os.Lstat(candidate)
			if err == nil && info.Mode()&os.ModeSymlink != 0 {
				candidate, err = filepath.EvalSymlinks(candidate)
				if err != nil {
					return "", fmt.Errorf("resolve shell permission path: %w", err)
				}
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("inspect shell permission path: %w", err)
			}
			base = candidate
		}
	}
	return base, nil
}

func staticShellPath(word *syntax.Word) (string, error) {
	name, ok := literalShellWord(word)
	if !ok || name == "" || strings.ContainsRune(name, 0) {
		return "", errors.New("expected a static shell path")
	}
	if first, ok := word.Parts[0].(*syntax.Lit); ok && strings.HasPrefix(first.Value, "~") {
		if name != "~" && !strings.HasPrefix(name, "~/") {
			return "", errors.New("shell path uses an unresolved home directory")
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		name = home + strings.TrimPrefix(name, "~")
	}
	return name, nil
}

func literalShellWord(word *syntax.Word) (string, bool) {
	var out strings.Builder
	if !appendShellWord(&out, word.Parts, false) {
		return "", false
	}
	return out.String(), true
}

func appendShellWord(out *strings.Builder, parts []syntax.WordPart, quoted bool) bool {
	for _, part := range parts {
		switch part := part.(type) {
		case *syntax.Lit:
			for i := 0; i < len(part.Value); i++ {
				ch := part.Value[i]
				if ch == '\\' && i+1 < len(part.Value) {
					next := part.Value[i+1]
					if !quoted || strings.ContainsRune("\\\"$`\n", rune(next)) {
						i++
						if next != '\n' {
							out.WriteByte(next)
						}
						continue
					}
				}
				if !quoted && strings.ContainsRune("*?[]{}", rune(ch)) {
					return false
				}
				out.WriteByte(ch)
			}
		case *syntax.SglQuoted:
			if part.Dollar {
				return false
			}
			out.WriteString(part.Value)
		case *syntax.DblQuoted:
			if part.Dollar || !appendShellWord(out, part.Parts, true) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func isShellVariableSensitive(name string) bool {
	switch name {
	case "PATH", "CDPATH", "FPATH", "HOME", "PWD", "OLDPWD", "IFS", "BASH_ENV", "ENV", "BASHOPTS", "SHELLOPTS", "ZDOTDIR", "PS4", "PROMPT_COMMAND":
		return true
	default:
		return strings.HasPrefix(name, "LD_") || strings.HasPrefix(name, "DYLD_")
	}
}

func isOpaqueShellCommand(name string) bool {
	switch name {
	case "eval", ".", "source", "trap", "alias", "unalias", "enable", "emulate", "set", "setopt", "unsetopt", "shopt", "hash", "exec",
		"env", "sudo", "doas", "su", "xargs", "nohup", "timeout", "nice", "ionice", "stdbuf", "watch", "coproc", "noglob", "nocorrect",
		"sh", "bash", "dash", "ash", "zsh", "fish", "ksh", "tcsh", "csh", "pwsh", "powershell", "cmd", "popd", "let", "read", "readarray",
		"mapfile", "compgen", "declare", "typeset", "local", "nameref", "unset", "unsetenv", "getopts", "test", "[":
		return true
	default:
		return false
	}
}

var shellTwoWordPrograms = strings.Fields("bazel brew bun cargo cdk cf cmake composer consul crictl deno docker eksctl firebase flyctl git go gradle helm heroku hugo ip kind kubectl kustomize make mc minikube mongosh mysql mvn ng npm npx nvm nx openssl pip pipenv pnpm poetry podman psql pulumi python pyenv rake rbenv redis-cli rustup serverless skaffold sls sst swift systemctl terraform tmux turbo ufw vault vercel volta wp yarn")
var shellThreeWordPrograms = strings.Fields("aws az doctl gcloud gh sfdx")
var shellThreeWordPairs = strings.Split("bun run,bun x,cargo add,cargo run,consul kv,deno task,docker builder,docker compose,docker container,docker image,docker network,docker volume,eksctl create,git config,git remote,git stash,ip addr,ip link,ip netns,ip route,kind create,kubectl kustomize,kubectl rollout,mc admin,npm exec,npm init,npm run,npm view,openssl req,openssl x509,pnpm dlx,pnpm exec,pnpm run,podman container,podman image,pulumi stack,terraform workspace,vault auth,vault kv,yarn dlx,yarn run", ",")

func (scan *shellPermissionScan) staticPrefix(args []*syntax.Word) bool {
	for _, word := range args[:scan.prefixLength(args)] {
		if _, literal := literalShellWord(word); !literal {
			return false
		}
	}
	return true
}

func (scan *shellPermissionScan) prefixLength(args []*syntax.Word) int {
	head := scan.text(args[0].Pos(), args[0].End())
	arity := 1
	switch {
	case slices.Contains(shellThreeWordPrograms, head):
		arity = 3
	case slices.Contains(shellTwoWordPrograms, head):
		arity = 2
	}
	if len(args) > 1 && slices.Contains(shellThreeWordPairs, head+" "+scan.text(args[1].Pos(), args[1].End())) {
		arity = 3
	}
	return min(arity, len(args))
}

func (scan *shellPermissionScan) rule(args []*syntax.Word) string {
	length := scan.prefixLength(args)
	prefix := make([]string, 0, length)
	for _, word := range args[:length] {
		prefix = append(prefix, scan.text(word.Pos(), word.End()))
	}
	return strings.Join(prefix, " ") + " *"
}
