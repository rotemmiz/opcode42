package serverv2

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
)

const (
	machineLinkPath = machinePath + "/link"
	machinePrologue = "opencode-link-v1"
	machineFrameMax = 65_535
	machineFrameTag = 16
	machinePieceMax = machineFrameMax - machineFrameTag - 1
	machineRekey    = 1 << 20
)

var errMachineLink = errors.New("machine link closed")

func isMachineLinkRequest(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.EscapedPath() == machineLinkPath && validNativePTYUpgrade(r)
}

type machineHello struct {
	Type      string  `json:"type"`
	Protocol  int     `json:"protocol"`
	OS        string  `json:"os"`
	Arch      string  `json:"arch"`
	Home      string  `json:"home"`
	Version   *string `json:"version"`
	Instance  string  `json:"instance"`
	Processes json.RawMessage
}

type machineLink struct {
	ctx    context.Context
	stop   context.CancelFunc
	socket *websocket.Conn

	send, receive *noise.CipherState
	hello         machineHello
	identity      ed25519.PublicKey
	writeMu       sync.Mutex

	mu      sync.Mutex
	nextID  int64
	pending map[int64]machineWait
}

func (machines *machineRuntime) connect(w http.ResponseWriter, r *http.Request) {
	entries, err := machineConfigEntries()
	if !isMachineLinkRequest(r) || err != nil || !experimentalFlag(entries, "machines") {
		notFound(w, r)
		return
	}
	select {
	case machines.handshakes <- struct{}{}:
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		<-machines.handshakes
		return
	}
	releaseLocation(r.Context())
	defer func() { _ = socket.Close(websocket.StatusPolicyViolation, "") }()
	socket.SetReadLimit(machineFrameMax)
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	cancelShutdown := context.AfterFunc(machines.ctx, stop)
	defer cancelShutdown()
	peer := &machineLink{ctx: ctx, stop: stop, socket: socket, pending: make(map[int64]machineWait)}
	handshake, cancel := context.WithTimeout(ctx, 10*time.Second)
	name, err := machines.accept(handshake, peer)
	cancel()
	<-machines.handshakes
	if err != nil {
		return
	}
	defer func() {
		machines.mu.Lock()
		if machines.links[name] == peer {
			delete(machines.links, name)
		}
		machines.mu.Unlock()
	}()
	go peer.keepalive()
	peer.serve()
}

func (machines *machineRuntime) accept(ctx context.Context, peer *machineLink) (string, error) {
	key, err := noise.DH25519.GenerateKeypair(rand.Reader)
	if err != nil {
		return "", err
	}
	state, err := noise.NewHandshakeState(noise.Config{
		CipherSuite: noise.NewCipherSuite(noise.DH25519, noise.CipherAESGCM, noise.HashSHA256),
		Pattern:     noise.HandshakeXX, Prologue: []byte(machinePrologue), StaticKeypair: key,
	})
	if err != nil {
		return "", err
	}
	first, err := peer.readFrame(ctx)
	if err != nil || len(first) != 32 {
		return "", errMachineLink
	}
	if _, _, _, err := state.ReadMessage(nil, first); err != nil {
		return "", err
	}
	identity, err := machines.identity(ctx)
	if err != nil {
		return "", err
	}
	h1 := machineFirstHash(first)
	signature := ed25519.Sign(identity, slices.Concat([]byte(machinePrologue+"/home:"), key.Public, h1))
	home := identity.Public().(ed25519.PublicKey)
	second, _, _, err := state.WriteMessage(nil, slices.Concat([]byte(home), signature))
	if err != nil {
		return "", err
	}
	if err := peer.socket.Write(ctx, websocket.MessageBinary, second); err != nil {
		return "", err
	}
	third, err := peer.readFrame(ctx)
	if err != nil || len(third) != 193 {
		return "", errMachineLink
	}
	payload, receive, send, err := state.ReadMessage(nil, third)
	if err != nil || len(payload) != 129 {
		return "", errMachineLink
	}
	public, proof, flag, secret := payload[:32], payload[32:96], payload[96], payload[97:]
	h2 := machineSecondHash(h1, second)
	signed := slices.Concat([]byte(machinePrologue+"/machine:"), state.PeerStatic(), h2)
	if flag > 1 || (flag == 0 && !bytes.Equal(secret, make([]byte, 32))) ||
		!ed25519.Verify(public, signed, proof) {
		return "", errMachineLink
	}
	name, err := machines.claim(ctx, public, secret, flag == 1)
	if err != nil {
		return "", err
	}
	peer.send, peer.receive = send, receive
	peer.identity = public
	if err := peer.writeFrame(ctx, []byte(name)); err != nil {
		return "", err
	}
	hello, err := peer.readMessage(ctx)
	if err != nil || json.Unmarshal(hello, &peer.hello) != nil ||
		peer.hello.Type != "hello" || peer.hello.Protocol != 3 ||
		peer.hello.OS == "" || peer.hello.Arch == "" || !machineAbsoluteHome(peer.hello.Home) ||
		peer.hello.Instance == "" || len(peer.hello.Processes) == 0 || peer.hello.Processes[0] != '[' {
		return "", errMachineLink
	}
	if err := machines.attach(ctx, name, public, peer); err != nil {
		return "", err
	}
	return name, nil
}

// The wire protocol signs the handshake transcript at two intermediate points.
// Noise's public ChannelBinding API is only available after the handshake.
func machineFirstHash(first []byte) []byte {
	var protocol [32]byte
	copy(protocol[:], "Noise_XX_25519_AESGCM_SHA256")
	return machineHash(protocol[:], []byte(machinePrologue), first, nil)
}

func machineSecondHash(previous, second []byte) []byte {
	// Ephemeral, encrypted static, encrypted identity proof.
	return machineHash(previous, second[:32], second[32:80], second[80:])
}

func machineHash(previous []byte, segments ...[]byte) []byte {
	for _, segment := range segments {
		digest := sha256.New()
		digest.Write(previous)
		digest.Write(segment)
		previous = digest.Sum(nil)
	}
	return previous
}

func (peer *machineLink) keepalive() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-peer.ctx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(peer.ctx, 30*time.Second)
			err := peer.socket.Ping(ctx)
			cancel()
			if err != nil {
				peer.stop()
				return
			}
		}
	}
}

func (peer *machineLink) readFrame(ctx context.Context) ([]byte, error) {
	kind, frame, err := peer.socket.Read(ctx)
	if err != nil {
		return nil, err
	}
	if kind != websocket.MessageBinary || len(frame) < machineFrameTag {
		return nil, errMachineLink
	}
	return frame, nil
}

func (peer *machineLink) readMessage(ctx context.Context) ([]byte, error) {
	var message []byte
	for {
		frame, err := peer.readFrame(ctx)
		if err != nil {
			return nil, err
		}
		plain, err := peer.receive.Decrypt(nil, nil, frame)
		if err != nil || len(plain) == 0 {
			return nil, errMachineLink
		}
		if peer.receive.Nonce()%machineRekey == 0 {
			peer.receive.Rekey()
		}
		// Read responses are requested in 1 MiB chunks. Allow room for base64 and metadata.
		if len(message)+len(plain)-1 > 4<<20 {
			return nil, errMachineLink
		}
		message = append(message, plain[1:]...)
		if plain[0] == 0 {
			return message, nil
		}
		if plain[0] != 1 || len(plain) != machinePieceMax+1 {
			return nil, errMachineLink
		}
	}
}

func (peer *machineLink) writeFrame(ctx context.Context, data []byte) error {
	encrypted, err := peer.send.Encrypt(nil, nil, data)
	if err == nil {
		if peer.send.Nonce()%machineRekey == 0 {
			peer.send.Rekey()
		}
		err = peer.socket.Write(ctx, websocket.MessageBinary, encrypted)
	}
	if err != nil {
		peer.stop()
	}
	return err
}

func (peer *machineLink) writeMessage(ctx context.Context, data []byte) error {
	peer.writeMu.Lock()
	defer peer.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if peer.ctx.Err() != nil {
		return errMachineLink
	}
	for len(data) > machinePieceMax {
		if err := peer.writeFrame(ctx, append([]byte{1}, data[:machinePieceMax]...)); err != nil {
			return err
		}
		data = data[machinePieceMax:]
	}
	return peer.writeFrame(ctx, append([]byte{0}, data...))
}

type machineReply struct {
	Type             string          `json:"type"`
	ID               int64           `json:"req"`
	OK               bool            `json:"ok"`
	Result           json.RawMessage `json:"result"`
	State            string          `json:"state"`
	Reason           *string         `json:"reason"`
	Message          *string         `json:"message"`
	RunningProcesses *int            `json:"runningProcesses"`
	ActiveForwards   *int            `json:"activeForwards"`
	Error            struct {
		Kind    string `json:"kind"`
		Message string `json:"message"`
		Actual  string `json:"actual"`
	} `json:"error"`
}

func (peer *machineLink) serve() {
	for {
		message, err := peer.readMessage(peer.ctx)
		if err != nil {
			return
		}
		var reply machineReply
		if err := json.Unmarshal(message, &reply); err != nil {
			return
		}
		peer.mu.Lock()
		waiting, found := peer.pending[reply.ID]
		matches := found && waiting.kind == reply.Type
		if matches {
			delete(peer.pending, reply.ID)
		}
		peer.mu.Unlock()
		if matches {
			waiting.reply <- reply
		}
	}
}

type machineRange struct {
	Offset int64 `json:"offset"`
	Length int64 `json:"length"`
}

type machineWait struct {
	kind  string
	reply chan machineReply
}

type machineRequest struct {
	Type    string        `json:"type"`
	ID      int64         `json:"req"`
	Call    string        `json:"call,omitempty"`
	Path    string        `json:"path,omitempty"`
	Range   *machineRange `json:"range,omitempty"`
	Version string        `json:"version,omitempty"`
	Mode    string        `json:"mode,omitempty"`
}

func (peer *machineLink) read(ctx context.Context, path string, offset, length int64) (machineReply, error) {
	return peer.request(ctx, machineRequest{Type: "fs", Call: "read", Path: path, Range: &machineRange{offset, length}}, 10*time.Second)
}

func (peer *machineLink) request(ctx context.Context, request machineRequest, timeout time.Duration) (machineReply, error) {
	peer.mu.Lock()
	peer.nextID++
	request.ID = peer.nextID
	replies := make(chan machineReply, 1)
	peer.pending[request.ID] = machineWait{request.Type, replies}
	peer.mu.Unlock()
	defer func() {
		peer.mu.Lock()
		delete(peer.pending, request.ID)
		peer.mu.Unlock()
	}()
	data, err := json.Marshal(request)
	if err != nil {
		return machineReply{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := peer.writeMessage(ctx, data); err != nil {
		return machineReply{}, err
	}
	select {
	case reply := <-replies:
		return reply, nil
	case <-ctx.Done():
		return machineReply{}, ctx.Err()
	case <-peer.ctx.Done():
		// A worker can send its first answer and exit immediately to restart.
		select {
		case reply := <-replies:
			return reply, nil
		default:
			return machineReply{}, errMachineLink
		}
	}
}
