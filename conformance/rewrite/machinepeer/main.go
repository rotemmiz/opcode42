// The Machine conformance peer serves only deterministic bytes on loopback.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
)

const prologue = "opencode-link-v1"
const fileContents = "machine-file0123456789!\n"

func checked(err error) {
	if err != nil {
		panic(err)
	}
}

func decodeInvite(text string) (home, secret []byte) {
	encoded, ok := strings.CutPrefix(text, "ocjoin_")
	if !ok {
		panic("invalid fixture invitation prefix")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(encoded)
	checked(err)
	var invite struct{ Home, Secret string }
	checked(json.Unmarshal(decoded, &invite))
	home, err = base64.RawURLEncoding.DecodeString(invite.Home)
	checked(err)
	secret, err = base64.RawURLEncoding.DecodeString(invite.Secret)
	checked(err)
	if len(home) != 32 || len(secret) != 32 {
		panic("invalid fixture invitation keys")
	}
	return home, secret
}

// Noise MixHash operates on the public transcript. The signatures bind
// intermediate frames, before the library's completed ChannelBinding.
func transcriptHash(previous, piece []byte) []byte {
	digest := sha256.New()
	digest.Write(previous)
	digest.Write(piece)
	return digest.Sum(nil)
}

func connect(client *websocket.Conn, home, secret []byte, identity ed25519.PrivateKey, version string, windows bool) (*noise.CipherState, *noise.CipherState) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	read := func() []byte {
		messageType, message, err := client.Read(ctx)
		checked(err)
		if messageType != websocket.MessageBinary {
			panic("machine link received text")
		}
		return message
	}
	write := func(message []byte) {
		checked(client.Write(ctx, websocket.MessageBinary, message))
	}

	key, err := noise.DH25519.GenerateKeypair(rand.Reader)
	checked(err)
	state, err := noise.NewHandshakeState(noise.Config{
		CipherSuite: noise.NewCipherSuite(noise.DH25519, noise.CipherAESGCM, noise.HashSHA256),
		Pattern:     noise.HandshakeXX, Initiator: true, Prologue: []byte(prologue), StaticKeypair: key,
	})
	checked(err)
	first, _, _, err := state.WriteMessage(nil, nil)
	checked(err)
	write(first)
	var protocol [32]byte
	copy(protocol[:], "Noise_XX_25519_AESGCM_SHA256")
	h1 := transcriptHash(transcriptHash(transcriptHash(protocol[:], []byte(prologue)), first), nil)
	second := read()
	if len(second) != 192 {
		panic(fmt.Sprintf("second frame has %d bytes", len(second)))
	}
	payload, _, _, err := state.ReadMessage(nil, second)
	checked(err)
	proof := bytes.Join([][]byte{[]byte("opencode-link-v1/home:"), state.PeerStatic(), h1}, nil)
	if !bytes.Equal(home, payload[:32]) || !ed25519.Verify(home, proof, payload[32:]) {
		panic("stock home proof does not match invitation")
	}
	h2 := transcriptHash(transcriptHash(transcriptHash(h1, second[:32]), second[32:80]), second[80:])
	proof = bytes.Join([][]byte{[]byte("opencode-link-v1/machine:"), key.Public, h2}, nil)
	flag := byte(0)
	if secret != nil {
		flag = 1
	} else {
		secret = make([]byte, 32)
	}
	proof = bytes.Join([][]byte{identity.Public().(ed25519.PublicKey), ed25519.Sign(identity, proof), {flag}, secret}, nil)
	third, writeCipher, readCipher, err := state.WriteMessage(nil, proof)
	checked(err)
	write(third)
	welcome, err := readCipher.Decrypt(nil, nil, read())
	checked(err)
	if string(welcome) != "fixture" {
		panic(errors.New("home greeted an incorrect machine"))
	}
	hello := map[string]any{
		"type": "hello", "protocol": 3, "os": "darwin", "arch": "arm64", "home": "/fixture", "instance": "fixture",
		"processes": []any{},
	}
	if version != "" {
		hello["version"] = version
	}
	if windows {
		hello["os"], hello["home"] = "win32", `C:\fixture`
	}
	body, err := json.Marshal(hello)
	checked(err)
	message, err := writeCipher.Encrypt(nil, nil, append([]byte{0}, body...))
	checked(err)
	write(message)
	return writeCipher, readCipher
}

func main() {
	var fixture struct {
		Port      int
		Join      string
		Reconnect bool
		Version   *string
		Windows   bool
	}
	checked(json.NewDecoder(os.Stdin).Decode(&fixture))
	home, secret := decodeInvite(fixture.Join)
	if fixture.Reconnect {
		secret = nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/api/experimental/machine/link", fixture.Port), nil)
	checked(err)
	defer func() { _ = client.CloseNow() }()
	// This fixture identity is stable across a local daemon restart.
	seed := sha256.Sum256([]byte("Opcode42 disposable Machine fixture"))
	version := "0.2.0"
	if fixture.Version != nil {
		version = *fixture.Version
	}
	send, receive := connect(client, home, secret, ed25519.NewKeyFromSeed(seed[:]), version, fixture.Windows)
	fmt.Println("paired")
	serve(client, send, receive, version)
}

func serve(client *websocket.Conn, send, receive *noise.CipherState, version string) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	const pieceLen = 65518
	data := bytes.Repeat([]byte(fileContents), 72000)
	for {
		var message []byte
		for {
			_, frame, err := client.Read(ctx)
			if err != nil {
				return
			}
			plain, err := receive.Decrypt(nil, nil, frame)
			checked(err)
			message = append(message, plain[1:]...)
			if plain[0] == 0 {
				break
			}
		}
		var req peerRequest
		checked(json.Unmarshal(message, &req))
		reply := fixtureReply(req, data, version)
		encoded, err := json.Marshal(reply)
		checked(err)
		for {
			tag := byte(0)
			n := len(encoded)
			if n > pieceLen {
				tag, n = 1, pieceLen
			}
			frame, err := send.Encrypt(nil, nil, append([]byte{tag}, encoded[:n]...))
			checked(err)
			checked(client.Write(ctx, websocket.MessageBinary, frame))
			encoded = encoded[n:]
			if tag == 0 {
				break
			}
		}
	}
}

type peerRequest struct {
	Type, Call, Path, Version, Mode string
	Req                             int64
	Range                           struct{ Offset, Length int64 }
}

func fixtureReply(req peerRequest, data []byte, version string) map[string]any {
	reply := map[string]any{"type": req.Type, "req": req.Req, "ok": true}
	if req.Type == "update" {
		switch {
		case req.Mode != "drain" && req.Mode != "force":
			panic("unknown fixture update mode")
		case req.Version == "1.0.0":
			reply["ok"], reply["reason"], reply["message"] = false, "refused", "fixture release refused"
		case req.Version == version:
			reply["state"] = "up-to-date"
		case req.Mode == "force":
			reply["state"] = "restarting"
		case req.Version == "0.2.0":
			// A first acknowledgement with no state means downloading.
		default:
			reply["state"], reply["runningProcesses"], reply["activeForwards"] = "draining", 2, 0
		}
		return reply
	}
	if req.Type != "fs" || req.Range.Offset < 0 || req.Range.Length < 0 {
		panic("unexpected fixture request")
	}
	req.Path = strings.TrimPrefix(strings.ReplaceAll(req.Path, `\`, "/"), "C:")
	switch req.Call {
	case "list":
		req.Path = strings.TrimSuffix(req.Path, "/")
		switch req.Path {
		case "/fixture/media.bin":
			return peerFileFailure(reply, "wrong_kind", "fixture file", "file")
		case "/fixture":
			reply["result"] = []map[string]string{
				{"name": "z-file", "type": "file"}, {"name": "b-dir", "type": "directory"},
				{"name": "a-link", "type": "symlink"}, {"name": "c-link", "type": "symlink"},
				{"name": "dangling", "type": "symlink"}, {"name": "locked", "type": "symlink"},
				{"name": "Public", "type": "directory"},
			}
			return reply
		case "/fixture/empty":
			reply["result"] = []any{}
			return reply
		}
	case "read":
		switch req.Path {
		case "/fixture/a-link", "/fixture/c-link", "/fixture/locked", "/fixture/dangling":
			if req.Range.Offset != 0 || req.Range.Length != 0 {
				panic("listing should probe symlinks with a zero-byte read")
			}
		case "/fixture/media.bin":
		default:
			return peerFileFailure(reply, "not_found", "fixture path missing", "")
		}
	}
	switch req.Path {
	case "/fixture/locked":
		return peerFileFailure(reply, "failed", "EACCES: fixture permission denied", "")
	case "/fixture/a-link":
		return peerFileFailure(reply, "wrong_kind", "fixture directory", "directory")
	case "/fixture/c-link", "/fixture/media.bin":
		start := min(int64(len(data)), req.Range.Offset)
		end := min(int64(len(data)), start+req.Range.Length)
		reply["result"] = map[string]any{
			"info":  map[string]any{"type": "file", "size": len(data), "mtimeMs": 1700000000000},
			"bytes": data[start:end],
		}
		return reply
	default:
		return peerFileFailure(reply, "not_found", "fixture path missing", "")
	}
}

func peerFileFailure(reply map[string]any, kind, message, actual string) map[string]any {
	reply["ok"] = false
	detail := map[string]any{"kind": kind, "message": message}
	if actual != "" {
		detail["actual"] = actual
	}
	reply["error"] = detail
	return reply
}
