package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"iter"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

type v2InstructionValue struct {
	Hash       string                   `json:"hash"`
	Block      string                   `json:"block"`
	References []V2ReferenceInstruction `json:"references,omitempty"`
}

// API entry keys cannot contain slashes, so built-in sources share the
// existing observation map without colliding with persisted entries.
const v2EnvironmentSource = "core/environment"

// V2InstructionBaseline is the model's starting context for the current epoch.
type V2InstructionBaseline struct {
	Text     string
	Sequence int64
}

// V2InstructionUpdate is emitted after the model observes an instruction change.
type V2InstructionUpdate struct {
	ID       string
	Sequence int64
	Created  int64
	Initial  bool
	Delta    map[string]string
	Text     string
}

// ObserveV2Instructions freezes the first model baseline and records later changes
// in model history. The baseline, update row, and event sequence commit together.
func (s *Store) ObserveV2Instructions(ctx context.Context, sessionID, environment string, references []V2ReferenceInstruction) (V2InstructionBaseline, *V2InstructionUpdate, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return V2InstructionBaseline{}, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	entries, err := readV2Instructions(ctx, tx, sessionID, true)
	if err != nil {
		return V2InstructionBaseline{}, nil, err
	}
	baseline, observed, err := readV2InstructionState(ctx, tx, sessionID)
	initial := errors.Is(err, sql.ErrNoRows)
	if initial {
		observed = make(map[string]v2InstructionValue)
	} else if err != nil {
		return V2InstructionBaseline{}, nil, err
	}
	update, err := diffV2Instructions(entries, observed, environment, references)
	if err != nil {
		return V2InstructionBaseline{}, nil, err
	}
	if !initial && len(update.Delta) == 0 {
		return baseline, nil, nil
	}
	update.Initial = initial
	sequence, err := currentV2Sequence(ctx, tx, sessionID)
	if err != nil {
		return V2InstructionBaseline{}, nil, err
	}
	update.Sequence = sequence + 1
	update.Created = time.Now().UnixMilli()
	update.ID = id.Ascending(id.Event)
	if initial {
		baseline = V2InstructionBaseline{Text: baselineV2Instructions(observed), Sequence: update.Sequence}
		update.Text = ""
	}
	if update.Text != "" {
		if err := appendV2InstructionNotice(ctx, tx, sessionID, update); err != nil {
			return V2InstructionBaseline{}, nil, err
		}
	}
	if err := writeV2InstructionState(ctx, tx, sessionID, baseline, observed, update.Sequence); err != nil {
		return V2InstructionBaseline{}, nil, err
	}
	if err := recordV2Sequence(ctx, tx, sessionID, update.Sequence); err != nil {
		return V2InstructionBaseline{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return V2InstructionBaseline{}, nil, err
	}
	return baseline, &update, nil
}

func diffV2Instructions(entries []v2InstructionSnapshot, observed map[string]v2InstructionValue, environment string, references []V2ReferenceInstruction) (V2InstructionUpdate, error) {
	update := V2InstructionUpdate{Delta: make(map[string]string)}
	var notices []string
	if references != nil {
		hash, notice, err := observeV2References(observed, references)
		if err != nil {
			return V2InstructionUpdate{}, err
		}
		if notice != "" {
			update.Delta[v2ReferenceSource] = hash
			notices = append(notices, notice)
		}
	}
	if environment != "" {
		// Use the same canonical JSON hash as other sources, including in the
		// initial event and in forks of this instruction baseline.
		value, _ := json.Marshal(environment)
		hash, err := v2InstructionHash(value)
		if err != nil {
			return V2InstructionUpdate{}, err
		}
		if previous := observed[v2EnvironmentSource]; hash != previous.Hash {
			block := "Here is some useful information about the environment you are running in:\n" + environment
			observed[v2EnvironmentSource] = v2InstructionValue{Hash: hash, Block: block}
			update.Delta[v2EnvironmentSource] = hash
			if previous.Hash != "" {
				block = "The environment you are running in is now:\n" + environment
			}
			notices = append(notices, block)
		}
	}
	for _, entry := range entries {
		previous, hadValue := observed[entry.Key]
		source := "api/" + entry.Key
		if entry.Removed {
			if hadValue {
				delete(observed, entry.Key)
				update.Delta[source] = "removed"
				notices = append(notices, `The context under "`+entry.Key+`" no longer applies. Disregard it.`)
			}
			continue
		}
		hash, err := v2InstructionHash(entry.Value)
		if err != nil {
			return V2InstructionUpdate{}, err
		}
		if hash == previous.Hash {
			continue
		}
		block, err := renderV2Instruction(entry.V2InstructionEntry)
		if err != nil {
			return V2InstructionUpdate{}, err
		}
		observed[entry.Key] = v2InstructionValue{Hash: hash, Block: block}
		update.Delta[source] = hash
		if hadValue {
			block = `The context under "` + entry.Key + `" changed and supersedes the previous value:` + "\n" + block
		}
		notices = append(notices, block)
	}
	update.Text = strings.Join(notices, "\n\n")
	return update, nil
}

func v2InstructionHash(value json.RawMessage) (string, error) {
	canonical, err := canonicalV2InstructionJSON(value)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:]), nil
}

func renderV2Instruction(entry V2InstructionEntry) (string, error) {
	var content string
	if entry.Value[0] == '"' {
		if err := json.Unmarshal(entry.Value, &content); err != nil {
			return "", err
		}
	} else {
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, entry.Value, "", "  "); err != nil {
			return "", err
		}
		content = pretty.String()
	}
	return `<context key="` + entry.Key + `">` + "\n" + content + "\n</context>", nil
}

func baselineV2Instructions(observed map[string]v2InstructionValue) string {
	var blocks []string
	for _, key := range orderedV2InstructionSources(maps.Keys(observed)) {
		blocks = append(blocks, observed[key].Block)
	}
	return strings.Join(blocks, "\n\n")
}

func orderedV2InstructionSources(keys iter.Seq[string]) []string {
	sources := slices.Collect(keys)
	priority := func(key string) int {
		switch key {
		case v2ReferenceSource:
			return 0
		case v2EnvironmentSource:
			return 1
		default:
			return 2
		}
	}
	slices.SortFunc(sources, func(a, b string) int {
		if order := priority(a) - priority(b); order != 0 {
			return order
		}
		return strings.Compare(a, b)
	})
	return sources
}

func appendV2InstructionNotice(ctx context.Context, tx *sql.Tx, sessionID string, update V2InstructionUpdate) error {
	sources := orderedV2InstructionSources(maps.Keys(update.Delta))
	record, err := json.Marshal(struct {
		ID          string         `json:"id"`
		Type        string         `json:"type"`
		Time        InboxTime      `json:"time"`
		Description string         `json:"description"`
		Text        string         `json:"text"`
		Metadata    map[string]any `json:"metadata"`
	}{
		ID: "msg_" + strings.TrimPrefix(update.ID, "evt_"), Type: "system", Time: InboxTime{Created: update.Created},
		Description: "Instructions updated: " + strings.Join(sources, ", "), Text: update.Text,
		Metadata: map[string]any{"notice": "instructions", "instructionSources": sources},
	})
	if err != nil {
		return err
	}
	return transcript.AppendNativeEvent(ctx, tx, sessionID, record, update.Sequence)
}

func readV2InstructionState(ctx context.Context, tx *sql.Tx, sessionID string) (V2InstructionBaseline, map[string]v2InstructionValue, error) {
	var baseline V2InstructionBaseline
	var state []byte
	if err := tx.QueryRowContext(ctx, `SELECT baseline, epoch_start, observed FROM session_v2_instruction_state WHERE session_id = ?`,
		sessionID).Scan(&baseline.Text, &baseline.Sequence, &state); err != nil {
		return V2InstructionBaseline{}, nil, err
	}
	var observed map[string]v2InstructionValue
	err := json.Unmarshal(state, &observed)
	return baseline, observed, err
}

func writeV2InstructionState(ctx context.Context, tx *sql.Tx, sessionID string, baseline V2InstructionBaseline, observed map[string]v2InstructionValue, sequence int64) error {
	state, err := json.Marshal(observed)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO session_v2_instruction_state (session_id, baseline, observed, epoch_start, through_seq)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT(session_id) DO UPDATE SET
		baseline = excluded.baseline, observed = excluded.observed, epoch_start = excluded.epoch_start, through_seq = excluded.through_seq`,
		sessionID, baseline.Text, string(state), baseline.Sequence, sequence)
	return err
}
