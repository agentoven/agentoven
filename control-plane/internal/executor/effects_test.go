package executor_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentoven/agentoven/control-plane/internal/executor"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

type effectJournal interface {
	executor.Journal
	executor.EffectJournal
}

// Both journals (the file journal of the community edition and the shared log journal Pro keeps in Postgres)
// hold a worker's record the same way.
func eachEffectJournal(t *testing.T, fn func(t *testing.T, j effectJournal)) {
	t.Run("file", func(t *testing.T) {
		j, err := executor.NewFileJournal(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		fn(t, j)
	})
	t.Run("log", func(t *testing.T) { fn(t, executor.NewLogJournal(newMemLog())) })
}

func TestAnEffectIsRecordedOnceWhateverHappensToTheWorker(t *testing.T) {
	eachEffectJournal(t, func(t *testing.T, j effectJournal) {
		ctx := context.Background()
		if err := j.Start(ctx, executor.JournalHeader{TraceID: "r", Kitchen: "k", Agent: &models.Agent{Name: "a"}, StartedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		args := json.RawMessage(`{"order":42}`)
		digest := executor.EffectArgsDigest(args)
		if digest != executor.EffectArgsDigest(json.RawMessage(`{ "order" : 42 }`)) {
			t.Fatal("whitespace must not change an argument digest")
		}
		e := executor.Effect{Position: 1, Kind: executor.EffectToolCall, Name: "refund", ArgsDigest: digest, Status: executor.EffectUnknown}
		if _, rec, err := j.RecordEffect(ctx, "r", e); err != nil || !rec {
			t.Fatalf("unknown: %v %v", rec, err)
		}
		e.Status, e.Response = executor.EffectOK, json.RawMessage(`{"refund":"r-1"}`)
		if _, rec, err := j.RecordEffect(ctx, "r", e); err != nil || !rec {
			t.Fatalf("outcome: %v %v", rec, err)
		}

		// Ten workers racing to record the same call: one answer is kept.
		var wg sync.WaitGroup
		answers := make(chan string, 10)
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				x := e
				x.Response = json.RawMessage(`{"refund":"other"}`)
				got, _, err := j.RecordEffect(ctx, "r", x)
				if err == nil {
					answers <- string(got.Response)
				}
			}(i)
		}
		wg.Wait()
		close(answers)
		for a := range answers {
			if !strings.Contains(a, "r-1") {
				t.Fatalf("a racing write replaced the recorded outcome: %s", a)
			}
		}
		found, err := j.FindEffect(ctx, "r", executor.EffectKey("r", 1, digest))
		if err != nil || found == nil || !strings.Contains(string(found.Response), "r-1") {
			t.Fatalf("find: %+v %v", found, err)
		}
		list, _ := j.ListEffects(ctx, "r")
		if len(list) != 1 || list[0].Status != executor.EffectOK {
			t.Fatalf("list: %+v", list)
		}

		if err := j.PutState(ctx, "r", "checkpoint", json.RawMessage(`{"n":1}`)); err != nil {
			t.Fatal(err)
		}
		if err := j.PutState(ctx, "r", "checkpoint", json.RawMessage(`{"n":2}`)); err != nil {
			t.Fatal(err)
		}
		if got, _ := j.GetState(ctx, "r", "checkpoint"); string(got) != `{"n":2}` {
			t.Fatalf("state: %s", got)
		}
		if got, _ := j.GetState(ctx, "r", "none"); got != nil {
			t.Fatalf("a state never saved: %s", got)
		}

		// The worker's records do not disturb the run itself.
		if js, err := j.Load(ctx, "r"); err != nil || js.Status != executor.RunRunning {
			t.Fatalf("load: %+v %v", js, err)
		}
		if err := j.MarkDone(ctx, "r", "ok", nil); err != nil {
			t.Fatal(err)
		}
		if _, _, err := j.RecordEffect(ctx, "r", executor.Effect{Position: 2, Kind: executor.EffectEvent, Status: executor.EffectOK}); !errors.Is(err, executor.ErrRunFinished) {
			t.Fatalf("a finished run: %v", err)
		}
		if err := j.PutState(ctx, "r", "checkpoint", json.RawMessage(`{}`)); !errors.Is(err, executor.ErrRunFinished) {
			t.Fatalf("state on a finished run: %v", err)
		}
	})
}
