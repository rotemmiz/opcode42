package config

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tailscale/hujson"
)

// PatchGlobal applies the V2 shell and title-model patch to the global file.
// The caller serializes reads and writes to the patch target.
func PatchGlobal(patch map[string]any) error {
	path, err := globalPatchPath()
	if err != nil {
		return err
	}
	original, err := readConfigBytes(path)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data := original
	if !exists {
		data = []byte("{}\n")
	}
	if shell, ok := patch["shell"]; ok {
		data, err = patchJSONC(data, shell, "shell")
		if err != nil {
			return err
		}
	}
	agents, _ := patch["agents"].(map[string]any)
	title, _ := agents["title"].(map[string]any)
	if model, ok := title["model"]; ok {
		data, err = patchTitleModel(data, model)
		if err != nil {
			return err
		}
	}
	if !bytes.HasSuffix(data, []byte("\n")) {
		data = append(data, '\n')
	}
	if exists && bytes.Equal(data, original) {
		return nil
	}
	return writeConfigFile(path, original, data, exists)
}

func globalPatchPath() (string, error) {
	dir := globalConfigDir()
	for _, name := range []string{"opencode.jsonc", "opencode.json"} {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err == nil && info.Mode().IsRegular() {
			return filepath.EvalSymlinks(path)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return filepath.Join(dir, "opencode.jsonc"), nil
}

func patchTitleModel(data []byte, model any) ([]byte, error) {
	updated, err := patchJSONC(data, model, "agents", "title", "model")
	if model != nil || err != nil {
		return updated, err
	}
	document, err := hujson.Parse(updated)
	if err != nil {
		return nil, err
	}
	legacy := document.Find("/small_model")
	if (legacy != nil && legacy.Value.Kind() == '"') || document.Find("/agent/title/model") != nil {
		if !configObject(document.Find("/agents/title")) {
			return patchJSONC(updated, map[string]any{}, "agents", "title")
		}
		return updated, nil
	}
	for _, path := range [][]string{{"agents", "title"}, {"agents"}} {
		value := document.Find("/" + strings.Join(path, "/"))
		if !configObject(value) || len(value.Value.(*hujson.Object).Members) != 0 {
			break
		}
		updated, err = patchJSONC(updated, nil, path...)
		if err != nil {
			return nil, err
		}
		document, err = hujson.Parse(updated)
		if err != nil {
			return nil, err
		}
	}
	return updated, nil
}

func patchJSONC(data []byte, value any, keys ...string) ([]byte, error) {
	document, err := hujson.Parse(data)
	if err != nil {
		return nil, err
	}
	if !configObject(&document) {
		return nil, fmt.Errorf("expected a configuration object")
	}
	path := "/" + strings.Join(keys, "/")
	if value == nil && document.Find(path) == nil {
		return data, nil
	}
	for i := 1; value != nil && i < len(keys); i++ {
		parent := "/" + strings.Join(keys[:i], "/")
		if !configObject(document.Find(parent)) {
			for j := len(keys) - 1; j >= i; j-- {
				value = map[string]any{keys[j]: value}
			}
			path = parent
			break
		}
	}
	op := map[string]any{"op": "remove", "path": path}
	if value != nil {
		op["op"], op["value"] = "add", value
		if existing := document.Find(path); existing != nil {
			if literal, ok := existing.Value.(hujson.Literal); ok {
				wire, err := json.Marshal(value)
				if err != nil {
					return nil, err
				}
				if bytes.Equal(literal, wire) {
					return data, nil
				}
			}
			op["op"] = "replace"
		}
	}
	wire, err := json.Marshal([]any{op})
	if err != nil {
		return nil, err
	}
	if err := document.Patch(wire); err != nil {
		return nil, err
	}
	return document.Pack(), nil
}

func configObject(value *hujson.Value) bool {
	return value != nil && value.Value.Kind() == '{'
}

func writeConfigFile(path string, original, data []byte, existed bool) error {
	mode := os.FileMode(0o666)
	existing, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err == nil {
		info, statErr := existing.Stat()
		if err := errors.Join(statErr, existing.Close()); err != nil {
			return err
		}
		mode = info.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if existed != (existing != nil) {
		return fmt.Errorf("configuration changed while being updated: %s", path)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	staged := filepath.Join(dir, ".opencode-config-"+rand.Text())
	temp, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer func() {
		_ = temp.Close()
		_ = os.Remove(staged)
	}()
	if _, err := temp.Write(data); err != nil {
		return err
	}
	if existing != nil {
		if err := temp.Chmod(mode); err != nil {
			return err
		}
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	current, err := readConfigBytes(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !bytes.Equal(current, original) || existed != (err == nil) {
		return fmt.Errorf("configuration changed while being updated: %s", path)
	}
	return os.Rename(staged, path)
}
