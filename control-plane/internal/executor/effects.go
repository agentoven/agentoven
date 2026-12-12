package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// The generalised run record (ADR-0064 part 8): besides the native loop's turns, a run records effects any
// engine produces, so a worker running an agent's own code (a framework, custom code) writes the same journal
// the Go loop does, and a resumed or replayed run is answered from it.
//
// An effect has a key: the run, its position in the run, and the digest of its arguments (part 7.2). Its
// outcome is recorded before the worker acts on the answer; recording the same key again returns what was
// recorded first, so a step that runs twice never runs an effect twice. A call whose outcome is unknown is
// repeated only if the tool is idempotent: that decision is the worker's, made with Status "unknown".

// Effect kinds.
const (
	EffectModelCall = "model_call"
	EffectToolCall  = "tool_call"
	EffectEvent     = "event"
)

// Effect statuses.
const (
	EffectOK      = "ok"
	EffectError   = "error"
	EffectUnknown = "unknown" // started, outcome not known (the worker died during it)
)

// MaxEffectBytes bounds one effect's recorded response, and MaxStateBytes one saved state.
const (
	MaxEffectBytes = 4 << 20
	MaxStateBytes  = 8 << 20
)

// Effect is one recorded effect of a run.
type Effect struct {
	Key        string             `json:"key"`
	Position   int                `json:"position"`
	Kind       string             `json:"kind"`
	Name       string             `json:"name,omitempty"`
	ArgsDigest string             `json:"args_digest,omitempty"`
	Status     string             `json:"status"`
	Response   json.RawMessage    `json:"response,omitempty"`
	Usage      *models.TokenUsage `json:"usage,omitempty"`
	Idempotent bool               `json:"idempotent,omitempty"`
	RecordedAt time.Time          `json:"recorded_at"`
}

// EffectJournal is a Journal a worker can write effects and saved state to. The file journal implements it;
// a journal that does not cannot host a worker-run agent.
type EffectJournal interface {
	// RecordEffect records e under its key and returns what is recorded for that key: e, or the effect
	// recorded first if the key was already there (recorded is then false).
	RecordEffect(ctx context.Context, traceID string, e Effect) (stored Effect, recorded bool, err error)
	// FindEffect returns the effect recorded under key, or nil.
	FindEffect(ctx context.Context, traceID, key string) (*Effect, error)
	// ListEffects returns every effect of the run in the order they were recorded.
	ListEffects(ctx context.Context, traceID string) ([]Effect, error)
	// PutState saves a named piece of the run's state (a framework's checkpoint); the last write wins.
	PutState(ctx context.Context, traceID, name string, data json.RawMessage) error
	// GetState returns the named state, or nil when none was saved.
	GetState(ctx context.Context, traceID, name string) (json.RawMessage, error)
}

// Refusals.
var (
	ErrRunFinished  = errors.New("the run has finished; nothing more can be recorded for it")
	ErrEffectShape  = errors.New("an effect needs a kind (model_call, tool_call or event), a position of 0 or more and a status (ok, error or unknown)")
	ErrEffectTooBig = errors.New("the effect's response is too large")
	ErrStateTooBig  = errors.New("the state is too large")
	ErrStateName    = errors.New("a state name is 1 to 128 letters, digits, '.', '-' or '_'")
)

// EffectKey is the key of an effect: the run, its position and the digest of its arguments.
func EffectKey(runID string, position int, argsDigest string) string {
	sum := sha256.Sum256([]byte(runID + "\x00" + strconv.Itoa(position) + "\x00" + argsDigest))
	return "eff_" + hex.EncodeToString(sum[:16])
}

// EffectArgsDigest is the digest of an effect's arguments as JSON (compacted, so whitespace does not change it).
func EffectArgsDigest(args json.RawMessage) string {
	if len(args) == 0 {
		return ""
	}
	var v interface{}
	if json.Unmarshal(args, &v) == nil {
		if c, err := json.Marshal(v); err == nil { // map keys come out sorted
			args = c
		}
	}
	sum := sha256.Sum256(args)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func validEffect(e Effect) error {
	switch e.Kind {
	case EffectModelCall, EffectToolCall, EffectEvent:
	default:
		return ErrEffectShape
	}
	switch e.Status {
	case EffectOK, EffectError, EffectUnknown:
	default:
		return ErrEffectShape
	}
	if e.Position < 0 {
		return ErrEffectShape
	}
	if len(e.Response) > MaxEffectBytes {
		return ErrEffectTooBig
	}
	return nil
}

func validStateName(n string) error {
	if len(n) == 0 || len(n) > 128 {
		return ErrStateName
	}
	for _, c := range n {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_') {
			return ErrStateName
		}
	}
	return nil
}

// ── Shared logic over a run's records ───────────────────────

func prepareEffect(traceID string, e Effect) (Effect, error) {
	if err := validEffect(e); err != nil {
		return Effect{}, err
	}
	if e.Key == "" {
		e.Key = EffectKey(traceID, e.Position, e.ArgsDigest)
	}
	if e.RecordedAt.IsZero() {
		e.RecordedAt = time.Now().UTC()
	}
	return e, nil
}

// decideEffect says whether e is to be appended to a run with records recs, or what is recorded already. An
// effect recorded as unknown (started, the worker died) is replaced by its outcome when one arrives.
func decideEffect(recs []journalRecord, e Effect) (Effect, bool, error) {
	for _, rec := range recs {
		switch {
		case rec.Type == "done":
			return Effect{}, false, ErrRunFinished
		case rec.Type == "effect" && rec.Effect != nil && rec.Effect.Key == e.Key && rec.Effect.Status != EffectUnknown:
			return *rec.Effect, false, nil // recorded first wins
		}
	}
	return e, true, nil
}

func findEffect(recs []journalRecord, key string) *Effect {
	var found *Effect
	for _, rec := range recs {
		if rec.Type == "effect" && rec.Effect != nil && rec.Effect.Key == key {
			e := *rec.Effect
			if found == nil || found.Status == EffectUnknown {
				found = &e
			}
		}
	}
	return found
}

func listEffects(recs []journalRecord) []Effect {
	out := []Effect{}
	index := map[string]int{}
	for _, rec := range recs {
		if rec.Type != "effect" || rec.Effect == nil {
			continue
		}
		if i, ok := index[rec.Effect.Key]; ok {
			if out[i].Status == EffectUnknown {
				out[i] = *rec.Effect
			}
			continue
		}
		index[rec.Effect.Key] = len(out)
		out = append(out, *rec.Effect)
	}
	return out
}

func lastState(recs []journalRecord, name string) json.RawMessage {
	var last json.RawMessage
	for _, rec := range recs {
		if rec.Type == "state" && rec.StateName == name {
			last = rec.State
		}
	}
	return last
}

func checkState(name string, data json.RawMessage) error {
	if err := validStateName(name); err != nil {
		return err
	}
	if len(data) > MaxStateBytes {
		return ErrStateTooBig
	}
	if !json.Valid(data) {
		return fmt.Errorf("state %q is not JSON", name)
	}
	return nil
}

func isFinished(recs []journalRecord) bool {
	for _, rec := range recs {
		if rec.Type == "done" {
			return true
		}
	}
	return false
}

// ── FileJournal ─────────────────────────────────────────────

func (j *FileJournal) RecordEffect(_ context.Context, traceID string, e Effect) (Effect, bool, error) {
	e, err := prepareEffect(traceID, e)
	if err != nil {
		return Effect{}, false, err
	}
	l := j.lockFor(traceID)
	l.Lock()
	defer l.Unlock()
	if _, err := j.runLocked(traceID); err != nil {
		return Effect{}, false, err
	}
	records, err := j.readAll(traceID)
	if err != nil {
		return Effect{}, false, err
	}
	stored, record, err := decideEffect(records, e)
	if err != nil || !record {
		return stored, false, err
	}
	if err := j.appendLocked(traceID, journalRecord{Type: "effect", Time: e.RecordedAt, Effect: &e}); err != nil {
		return Effect{}, false, err
	}
	return e, true, nil
}

func (j *FileJournal) FindEffect(_ context.Context, traceID, key string) (*Effect, error) {
	records, err := j.readAll(traceID)
	if err != nil {
		return nil, err
	}
	return findEffect(records, key), nil
}

func (j *FileJournal) ListEffects(_ context.Context, traceID string) ([]Effect, error) {
	records, err := j.readAll(traceID)
	if err != nil {
		return nil, err
	}
	return listEffects(records), nil
}

func (j *FileJournal) PutState(_ context.Context, traceID, name string, data json.RawMessage) error {
	if err := checkState(name, data); err != nil {
		return err
	}
	l := j.lockFor(traceID)
	l.Lock()
	defer l.Unlock()
	if _, err := j.runLocked(traceID); err != nil {
		return err
	}
	records, err := j.readAll(traceID)
	if err != nil {
		return err
	}
	if isFinished(records) {
		return ErrRunFinished
	}
	return j.appendLocked(traceID, journalRecord{Type: "state", Time: time.Now().UTC(), StateName: name, State: data})
}

func (j *FileJournal) GetState(_ context.Context, traceID, name string) (json.RawMessage, error) {
	records, err := j.readAll(traceID)
	if err != nil {
		return nil, err
	}
	return lastState(records, name), nil
}

// ── LogJournal (the shared journal, Postgres in Pro) ───────

func (j *LogJournal) RecordEffect(ctx context.Context, traceID string, e Effect) (Effect, bool, error) {
	e, err := prepareEffect(traceID, e)
	if err != nil {
		return Effect{}, false, err
	}
	var stored Effect
	recorded := false
	err = j.write(ctx, traceID, func(tx RecordTx, _ *logRun) ([]journalRecord, error) {
		raw, err := tx.Records()
		if err != nil {
			return nil, err
		}
		recs, err := decode(raw)
		if err != nil {
			return nil, err
		}
		s, record, err := decideEffect(recs, e)
		if err != nil {
			return nil, err
		}
		stored, recorded = s, record
		if !record {
			return nil, nil
		}
		return []journalRecord{{Type: "effect", Time: e.RecordedAt, Effect: &e}}, nil
	})
	if err != nil {
		return Effect{}, false, err
	}
	return stored, recorded, nil
}

func (j *LogJournal) readRecords(ctx context.Context, traceID string) ([]journalRecord, error) {
	raw, err := j.log.Read(ctx, traceID)
	if err != nil {
		return nil, err
	}
	return decode(raw)
}

func (j *LogJournal) FindEffect(ctx context.Context, traceID, key string) (*Effect, error) {
	recs, err := j.readRecords(ctx, traceID)
	if err != nil {
		return nil, err
	}
	return findEffect(recs, key), nil
}

func (j *LogJournal) ListEffects(ctx context.Context, traceID string) ([]Effect, error) {
	recs, err := j.readRecords(ctx, traceID)
	if err != nil {
		return nil, err
	}
	return listEffects(recs), nil
}

func (j *LogJournal) PutState(ctx context.Context, traceID, name string, data json.RawMessage) error {
	if err := checkState(name, data); err != nil {
		return err
	}
	return j.write(ctx, traceID, func(tx RecordTx, _ *logRun) ([]journalRecord, error) {
		raw, err := tx.Records()
		if err != nil {
			return nil, err
		}
		recs, err := decode(raw)
		if err != nil {
			return nil, err
		}
		if isFinished(recs) {
			return nil, ErrRunFinished
		}
		return []journalRecord{{Type: "state", Time: time.Now().UTC(), StateName: name, State: data}}, nil
	})
}

func (j *LogJournal) GetState(ctx context.Context, traceID, name string) (json.RawMessage, error) {
	recs, err := j.readRecords(ctx, traceID)
	if err != nil {
		return nil, err
	}
	return lastState(recs, name), nil
}

var _ EffectJournal = (*LogJournal)(nil)
var _ EffectJournal = (*FileJournal)(nil)
