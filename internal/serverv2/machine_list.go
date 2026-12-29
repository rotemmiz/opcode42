package serverv2

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type machineDirectoryEntry struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type machineFileEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
}

func (machines *machineRuntime) listFiles(w http.ResponseWriter, r *http.Request) {
	text, ok := parseMachineFileQuery(w, r)
	if !ok {
		return
	}
	name, file, peer := machines.locateFileRequest(w, r, text)
	if peer == nil {
		return
	}
	reply, err := peer.request(r.Context(), machineRequest{Type: "fs", Call: "list", Path: file}, 10*time.Second)
	if err != nil {
		machineUnavailable(w, name)
		return
	}
	if !reply.OK {
		machineFileFailure(w, name, text, "Directory", reply)
		return
	}
	var listing []machineDirectoryEntry
	if err := json.Unmarshal(reply.Result, &listing); err != nil || listing == nil {
		machineUnavailable(w, name)
		return
	}
	entries := make([]machineFileEntry, len(listing))
	group, ctx := errgroup.WithContext(r.Context())
	group.SetLimit(8)
	for i, item := range listing {
		if !validMachineChild(item.Name, peer.hello.OS == "win32") {
			continue
		}
		absolute := path.Join(file, item.Name)
		if item.Type != "symlink" {
			entries[i] = machineFileEntry{name + ":" + absolute, item.Type}
			continue
		}
		group.Go(func() error {
			kind, err := peer.followDirectoryLink(ctx, absolute)
			entries[i] = machineFileEntry{name + ":" + absolute, kind}
			return err
		})
	}
	if err := group.Wait(); err != nil {
		machineUnavailable(w, name)
		return
	}
	entries = slices.DeleteFunc(entries, func(entry machineFileEntry) bool {
		return entry.Type != "file" && entry.Type != "directory"
	})
	order := collate.New(language.English)
	slices.SortStableFunc(entries, func(a, b machineFileEntry) int {
		if a.Type != b.Type {
			return strings.Compare(a.Type, b.Type)
		}
		return order.CompareString(a.Path, b.Path)
	})
	writeJSON(w, http.StatusOK, dataResponse[[]machineFileEntry]{entries})
}

func validMachineChild(name string, windows bool) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00") &&
		(!windows || !strings.ContainsAny(name, `:\`))
}

func (peer *machineLink) followDirectoryLink(ctx context.Context, file string) (string, error) {
	reply, err := peer.read(ctx, file, 0, 0)
	if err != nil {
		return "", err
	}
	if reply.OK {
		result, err := decodeMachineFile(reply)
		return result.Info.Type, err
	}
	if reply.Error.Kind == "wrong_kind" {
		return reply.Error.Actual, nil
	}
	// A dangling or unreadable symlink is omitted.
	return "", nil
}
