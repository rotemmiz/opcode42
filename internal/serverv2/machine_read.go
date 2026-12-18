package serverv2

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/auth"
)

var (
	machineWindowsShare = regexp.MustCompile(`^[\\/]{2}`)
	machineModeDenied   = regexp.MustCompile(`(?i)EACCES|EPERM|permission denied|access is denied`)
)

func machineAbsoluteHome(home string) bool {
	return strings.HasPrefix(home, "/") || machineFileDrivePath.MatchString(home) || strings.HasPrefix(home, `\\`)
}

func isTicketedMachineRead(r *http.Request, authConfig auth.Config) bool {
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || r.URL.EscapedPath() != machineFileReadPath {
		return false
	}
	token, _ := queryString(r.URL.RawQuery, "ticket")
	path, _ := queryString(r.URL.RawQuery, "path")
	return token != nil && path != nil && authConfig.VerifyV2MachineFileTicket(*token, *path, time.Now())
}

func (machines *machineRuntime) readFile(w http.ResponseWriter, r *http.Request) {
	text, ok := parseMachineFileQuery(w, r)
	if !ok {
		return
	}
	ticket, reason := queryString(r.URL.RawQuery, "ticket")
	if reason != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "ticket", reason))
		return
	}
	if machines.auth.Required() && ticket != nil && *ticket != "" &&
		!machines.auth.VerifyV2MachineFileTicket(*ticket, text, time.Now()) {
		writeJSON(w, http.StatusUnauthorized, apiError{"UnauthorizedError", "File ticket is invalid, expired or for another path"})
		return
	}
	name, file, peer := machines.locateFileRequest(w, r, text)
	if peer == nil {
		return
	}
	reply, err := peer.read(r.Context(), file, 0, 1)
	if err != nil {
		machineUnavailable(w, name)
		return
	}
	if !reply.OK {
		machineFileFailure(w, name, text, "File", reply)
		return
	}
	info, err := decodeMachineFile(reply)
	if err != nil || info.Info.Type != "file" {
		writeWorkspaceFileNotFound(w, text, "File")
		return
	}
	basename := path.Base(strings.ReplaceAll(file, `\`, "/"))
	serveFileContent(w, r, info.Info.Size, int64(info.Info.Modified), basename, basename, func(offset, length int64) {
		machines.copyFile(r.Context(), w, peer, name, file, info.Info, offset, length)
	})
}

func (machines *machineRuntime) locateFileRequest(w http.ResponseWriter, r *http.Request, text string) (string, string, *machineLink) {
	if !validMachineFileQuery(w, text) {
		return "", "", nil
	}
	name, requested, _ := strings.Cut(text, ":")
	peer, exists := machines.lookupPeer(w, r, name)
	if !exists {
		return "", "", nil
	}
	if peer == nil {
		machineUnavailable(w, name)
		return "", "", nil
	}
	file, message := locateMachineFile(name, requested, peer.hello)
	if message != "" {
		writeGenerationInputError(w, "path", message)
		return "", "", nil
	}
	return name, file, peer
}

func (machines *machineRuntime) lookupPeer(w http.ResponseWriter, r *http.Request, name string) (*machineLink, bool) {
	peer, err := machines.pairedPeer(r.Context(), name)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeMachineMissing(w, name)
	case err != nil:
		writeUnexpected(w, r, err)
	}
	return peer, err == nil
}

func machineUnavailable(w http.ResponseWriter, name string) {
	writeServiceUnavailable(w, name, "machine "+name+" is offline")
}

func machineFileFailure(w http.ResponseWriter, name, source, kind string, reply machineReply) {
	switch reply.Error.Kind {
	case "not_found", "wrong_kind":
		writeWorkspaceFileNotFound(w, source, kind)
	default:
		message := name + " could not serve " + source + ": " + reply.Error.Message
		if machineModeDenied.MatchString(reply.Error.Message) {
			writeJSON(w, http.StatusForbidden, apiError{"ForbiddenError", message})
		} else {
			writeMachineConflict(w, source, message)
		}
	}
}

func locateMachineFile(name, original string, hello machineHello) (string, string) {
	windows := hello.OS == "win32"
	written, home := original, hello.Home
	if windows {
		written, home = strings.ReplaceAll(written, `\`, "/"), strings.ReplaceAll(home, `\`, "/")
	}
	if written == "~" || strings.HasPrefix(written, "~/") {
		written = strings.TrimSuffix(home, "/") + written[1:]
	}
	if windows {
		if machineWindowsShare.MatchString(written) {
			return "", "Windows network shares and device paths are not read on machines: " +
				quoteJSONString(name+":"+original) + ". Write " + name + `:C:\… or ` + name + ":~/…"
		}
		if machineFileDrivePath.MatchString(written) {
			// Clean never removes the drive root or resolves against the server's cwd.
			return written[:2] + cleanMachineFilePath(written[2:]), ""
		}
	} else if strings.HasPrefix(written, "/") {
		return cleanMachineFilePath(written), ""
	}
	absolute := name + ":/…"
	if windows {
		absolute = name + `:C:\…`
	}
	return "", "Machine paths are absolute or start with ~/: write " + absolute + " or " + name + ":~/… (for a local folder with that name, start with ./)"
}

func cleanMachineFilePath(original string) string {
	normalized := path.Clean(original)
	if strings.HasSuffix(original, "/") && normalized != "/" {
		return normalized + "/"
	}
	return normalized
}

type machineFileInfo struct {
	Type     string  `json:"type"`
	Size     int64   `json:"size"`
	Modified float64 `json:"mtimeMs"`
}

type machineFileResponse struct {
	Info  machineFileInfo `json:"info"`
	Bytes []byte          `json:"bytes"`
}

func decodeMachineFile(reply machineReply) (machineFileResponse, error) {
	var result machineFileResponse
	if err := json.Unmarshal(reply.Result, &result); err != nil {
		return result, err
	}
	if result.Info.Size < 0 {
		return result, errors.New("negative Machine file size")
	}
	return result, nil
}

func (machines *machineRuntime) copyFile(ctx context.Context, w http.ResponseWriter, peer *machineLink, name, file string,
	info machineFileInfo, offset, length int64,
) {
	for length > 0 {
		chunk := min(int64(1<<20), length)
		reply, err := machines.readFileChunk(ctx, peer, name, file, offset, chunk)
		if err != nil || !reply.OK {
			return
		}
		value, err := decodeMachineFile(reply)
		if err != nil || value.Info != info || int64(len(value.Bytes)) != chunk {
			return
		}
		if _, err := w.Write(value.Bytes); err != nil {
			return
		}
		offset, length = offset+chunk, length-chunk
	}
}

func (machines *machineRuntime) readFileChunk(ctx context.Context, peer *machineLink, name, path string, offset, length int64) (machineReply, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	identity := peer.identity
	for {
		if peer != nil {
			if !identity.Equal(peer.identity) {
				return machineReply{}, errMachineLink
			}
			reply, err := peer.read(ctx, path, offset, length)
			if err == nil || peer.ctx.Err() == nil {
				return reply, err
			}
		}
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return machineReply{}, ctx.Err()
		case <-timer.C:
		}
		var err error
		peer, err = machines.pairedPeer(ctx, name)
		if err != nil {
			return machineReply{}, err
		}
	}
}
