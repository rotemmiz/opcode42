package serverv2

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/auth"
)

const machinePath = "/api/experimental/machine"

type machineRuntime struct {
	db         *sql.DB
	ctx        context.Context
	auth       auth.Config
	handshakes chan struct{}
	mu         sync.Mutex
	links      map[string]*machineLink
}

func newMachineRuntime(ctx context.Context, db *sql.DB, config auth.Config) *machineRuntime {
	return &machineRuntime{
		db: db, ctx: ctx, auth: config, handshakes: make(chan struct{}, 32),
		links: make(map[string]*machineLink),
	}
}

func (machines *machineRuntime) register(mux chi.Router) {
	mux.Get(machinePath, machines.list)
	mux.Post(machinePath, machines.add)
	mux.Delete(machinePath+"/{name}", machines.remove)
	mux.Post(machinePath+"/{name}/update", machines.update)
	mux.Get(machinePath+"/file/list", machines.listFiles)
	mux.Get(machineFileReadPath, machines.readFile)
	mux.Get(machineLinkPath, machines.connect)
}

type machineReach struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

func (machines *machineRuntime) add(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Name    string         `json:"name"`
		Reach   []machineReach `json:"reach"`
		Replace bool           `json:"replace"`
	}
	if !decodeMutation(w, r, "machineAdd", &input) || !requireMachines(w) {
		return
	}
	if !validMachineName(input.Name) {
		writeMachineInvalid(w, "invalid_name", "name", quoteJSONString(input.Name)+
			" is not a machine name. Use lowercase letters, digits and hyphens, starting with a letter, 2 to 63 characters, and not \"local\".")
		return
	}
	expires := time.Now().Add(5 * time.Minute).UnixMilli()
	var secret [32]byte
	_, _ = rand.Read(secret[:])
	ctx := r.Context()
	identity, err := machines.identity(ctx)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	body, err := json.Marshal(struct {
		Version int            `json:"v"`
		Home    string         `json:"home"`
		Secret  string         `json:"secret"`
		Expires int64          `json:"expires"`
		Reach   []machineReach `json:"reach"`
	}{1, base64.RawURLEncoding.EncodeToString(identity.Public().(ed25519.PublicKey)),
		base64.RawURLEncoding.EncodeToString(secret[:]), expires, input.Reach})
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	join := "ocjoin_" + base64.RawURLEncoding.EncodeToString(body)
	if len(join) > 4096 {
		writeMachineInvalid(w, "join_too_long", "reach", fmt.Sprintf("Join string is %d characters, exceeding the 4096-character limit.", len(join)))
		return
	}
	digest := sha256.Sum256(secret[:])
	var name string
	err = machines.db.QueryRowContext(ctx, `
		INSERT INTO v2_machine (id, invite, expires, replace) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET invite = excluded.invite, expires = excluded.expires, replace = excluded.replace
		WHERE v2_machine.key IS NULL OR excluded.replace
		RETURNING id`, input.Name, digest[:], expires, input.Replace).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		writeMachineConflict(w, input.Name, quoteJSONString(input.Name)+" is already paired. Use replace to pair it again.")
		return
	}
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[any]{struct {
		Name    string         `json:"name"`
		Join    string         `json:"join"`
		Expires int64          `json:"expires"`
		Reach   []machineReach `json:"reach"`
	}{name, join, expires, input.Reach}})
}

func (machines *machineRuntime) identity(ctx context.Context) (ed25519.PrivateKey, error) {
	var seed []byte
	const get = "SELECT seed FROM v2_machine_identity WHERE id = 1"
	err := machines.db.QueryRowContext(ctx, get).Scan(&seed)
	if errors.Is(err, sql.ErrNoRows) {
		seed = make([]byte, ed25519.SeedSize)
		_, _ = rand.Read(seed)
		if _, err := machines.db.ExecContext(ctx, "INSERT OR IGNORE INTO v2_machine_identity VALUES (1, ?)", seed); err != nil {
			return nil, err
		}
		err = machines.db.QueryRowContext(ctx, get).Scan(&seed)
	}
	if err != nil {
		return nil, err
	}
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("invalid stored Machine identity")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func (machines *machineRuntime) claim(ctx context.Context, public, secret []byte, hasSecret bool) (string, error) {
	machines.mu.Lock()
	defer machines.mu.Unlock()
	var name string
	err := machines.db.QueryRowContext(ctx, "SELECT id FROM v2_machine WHERE key = ?", public).Scan(&name)
	if !errors.Is(err, sql.ErrNoRows) || !hasSecret {
		return name, err
	}
	digest := sha256.Sum256(secret)
	err = machines.db.QueryRowContext(ctx, `
		UPDATE v2_machine SET key = ?, invite = NULL, expires = NULL, replace = 0
		WHERE invite = ? AND expires > ? AND (key IS NULL OR replace)
		RETURNING id`, public, digest[:], time.Now().UnixMilli()).Scan(&name)
	if err == nil {
		machines.detachLocked(name)
	}
	return name, err
}

func (machines *machineRuntime) detachLocked(name string) {
	if peer := machines.links[name]; peer != nil {
		delete(machines.links, name)
		peer.stop()
	}
}

func (machines *machineRuntime) attach(ctx context.Context, name string, key []byte, peer *machineLink) error {
	machines.mu.Lock()
	defer machines.mu.Unlock()
	var expected []byte
	err := machines.db.QueryRowContext(ctx, "SELECT key FROM v2_machine WHERE id = ?", name).Scan(&expected)
	if err != nil || !bytes.Equal(expected, key) {
		return errMachineLink
	}
	machines.detachLocked(name)
	machines.links[name] = peer
	return nil
}

// Read the committed pairing before dispatch so a different listener's
// removal or replacement takes effect for this listener's existing socket.
func (machines *machineRuntime) pairedPeer(ctx context.Context, name string) (*machineLink, error) {
	machines.mu.Lock()
	defer machines.mu.Unlock()
	var key []byte
	err := machines.db.QueryRowContext(ctx, "SELECT key FROM v2_machine WHERE id = ?", name).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		machines.detachLocked(name)
	}
	if err != nil {
		return nil, err
	}
	return machines.matchPeerLocked(name, key), nil
}

func (machines *machineRuntime) matchPeerLocked(name string, key []byte) *machineLink {
	peer := machines.links[name]
	if peer != nil && (peer.ctx.Err() != nil || !bytes.Equal(peer.identity, key)) {
		machines.detachLocked(name)
		return nil
	}
	return peer
}

func (machines *machineRuntime) remove(w http.ResponseWriter, r *http.Request) {
	if !requireMachines(w) {
		return
	}
	name := chi.URLParam(r, "name")
	machines.mu.Lock()
	result, err := machines.db.ExecContext(r.Context(), "DELETE FROM v2_machine WHERE id = ?", name)
	if err == nil {
		machines.detachLocked(name)
	}
	machines.mu.Unlock()
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	removed, err := result.RowsAffected()
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if removed == 0 {
		writeMachineMissing(w, name)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type machineStatus struct {
	Type       string            `json:"type"`
	OS         string            `json:"os,omitempty"`
	Arch       string            `json:"arch,omitempty"`
	Version    *string           `json:"version,omitempty"`
	Connection map[string]string `json:"connection,omitempty"`
}

type machineInfo struct {
	ID     string        `json:"id"`
	Status machineStatus `json:"status"`
}

func (machines *machineRuntime) list(w http.ResponseWriter, r *http.Request) {
	if !requireMachines(w) {
		return
	}
	result, err := machines.infos(r.Context())
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[[]machineInfo]{result})
}

func (machines *machineRuntime) infos(ctx context.Context) ([]machineInfo, error) {
	machines.mu.Lock()
	defer machines.mu.Unlock()
	rows, err := machines.db.QueryContext(ctx, "SELECT id, key FROM v2_machine ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := []machineInfo{}
	for rows.Next() {
		var name string
		var key []byte
		if err := rows.Scan(&name, &key); err != nil {
			return nil, err
		}
		status := machineStatus{Type: "unpaired"}
		if peer := machines.matchPeerLocked(name, key); peer != nil {
			status = machineStatus{
				Type: "online", OS: peer.hello.OS, Arch: peer.hello.Arch, Version: peer.hello.Version,
				Connection: map[string]string{"type": "websocket"},
			}
		} else if key != nil {
			status.Type = "offline"
		}
		result = append(result, machineInfo{ID: name, Status: status})
	}
	return result, rows.Err()
}

func writeMachineConflict(w http.ResponseWriter, name, message string) {
	writeJSON(w, http.StatusConflict, struct {
		apiError
		Resource string `json:"resource"`
	}{apiError{"ConflictError", message}, name})
}

func writeMachineMissing(w http.ResponseWriter, name string) {
	writeJSON(w, http.StatusNotFound, struct {
		apiError
		Machine string `json:"machine"`
	}{apiError{"MachineNotFoundError", "No machine named " + quoteJSONString(name) + "."}, name})
}

func writeMachineInvalid(w http.ResponseWriter, kind, field, message string) {
	writeJSON(w, http.StatusBadRequest, struct {
		apiError
		Kind  string `json:"kind,omitempty"`
		Field string `json:"field"`
	}{apiError{"InvalidRequestError", message}, kind, field})
}
