package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"syscall"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/rotemmiz/opcode42/internal/resource"
)

const skillManifest = "SKILL.md"

// ErrSkillFileNotFound indicates that the server did not register the requested file.
var ErrSkillFileNotFound = errors.New("MCP skill file not found")

type skillCacheKey struct {
	skill string
	file  skillResource
}

// ManifestContent is the cached Markdown body, or empty before the first read.
func (skill Skill) ManifestContent() string {
	data, _ := skill.cached(skill.files[skillManifest])
	return string(data)
}

// Files lists the validated relative paths advertised by the server.
func (skill Skill) Files() []string {
	return slices.Sorted(maps.Keys(skill.files))
}

func (skill Skill) cached(file skillResource) ([]byte, bool) {
	cache := skill.owner.cache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	data, ok := cache.verified[skillCacheKey{skill: skill.uri, file: file}]
	return data, ok
}

// Read checks the advertised file length and digest before returning any bytes.
// It returns the Markdown body for the manifest and reports a new cached read.
func (skill Skill) Read(ctx context.Context, name string) ([]byte, bool, error) {
	file, ok := skill.files[name]
	if !ok {
		return nil, false, ErrSkillFileNotFound
	}
	if data, ok := skill.cached(file); ok {
		return data, false, nil
	}
	data, err := skill.read(ctx, name, file)
	if err != nil {
		return nil, false, err
	}
	cache := skill.owner.cache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	key := skillCacheKey{skill: skill.uri, file: file}
	if cached, ok := cache.verified[key]; ok {
		return cached, false, nil
	}
	cache.verified[key] = data
	return data, true, nil
}

func (skill Skill) read(ctx context.Context, name string, file skillResource) ([]byte, error) {
	if skill.owner.client == nil || skill.owner.ctx.Err() != nil {
		return nil, skill.owner.offlineError()
	}
	ctx, cancel := context.WithTimeout(ctx, skill.owner.execution)
	defer cancel()
	stop := context.AfterFunc(skill.owner.ctx, cancel)
	defer stop()
	request := mcp.ReadResourceRequest{}
	request.Params.URI = file.URI
	reply, err := skill.owner.client.ReadResource(ctx, request)
	if err != nil {
		if errors.Is(err, transport.ErrTransportClosed) || errors.Is(err, transport.ErrSessionTerminated) ||
			errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) ||
			errors.Is(err, syscall.EPIPE) {
			return nil, skillOfflineError{message: err.Error(), transportFailed: true}
		}
		return nil, err
	}
	data, err := skillResourceBytes(reply, file.URI)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != file.Size {
		return nil, fmt.Errorf("%s is %d bytes; the skill entry lists %d", file.URI, len(data), file.Size)
	}
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(data))
	if digest != file.Digest {
		return nil, fmt.Errorf("%s has digest %s; the skill entry lists %s", file.URI, digest, file.Digest)
	}
	if name == skillManifest {
		fields, body, err := resource.ParseV2SkillMarkdown(string(data))
		if err != nil || fields["name"] != skill.name || fields["description"] != skill.Description {
			return nil, fmt.Errorf("%s frontmatter does not match the skill entry", file.URI)
		}
		return []byte(body), nil
	}
	return data, nil
}

func skillResourceBytes(reply *mcp.ReadResourceResult, uri string) ([]byte, error) {
	if reply == nil {
		return nil, errors.New("empty resource response")
	}
	for _, contents := range reply.Contents {
		switch file := contents.(type) {
		case mcp.TextResourceContents:
			if file.URI == uri {
				return []byte(file.Text), nil
			}
		case mcp.BlobResourceContents:
			if file.URI == uri {
				return base64.StdEncoding.DecodeString(file.Blob)
			}
		}
	}
	return nil, fmt.Errorf("%s was absent from the resource response", uri)
}
