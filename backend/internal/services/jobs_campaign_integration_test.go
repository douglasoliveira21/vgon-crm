package services

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A campaign takes hours; it must not keep bots and e-mails waiting.
func TestCampaignsDoNotHoldTheQueue(t *testing.T) {
	f := newBotFixture(t, "[]", "[]")
	// Already running, with two workers: fewer than the campaigns below.
	queue := f.engine.jobs
	started, ran := make(chan bool, 3), make(chan bool, 1)
	queue.Register("campaign.send", func(ctx context.Context, _ json.RawMessage) error {
		started <- true
		<-ctx.Done()
		return ctx.Err()
	})
	queue.Register("test.other", func(context.Context, json.RawMessage) error { ran <- true; return nil })
	enqueue := func(kind string) {
		if _, err := queue.Enqueue(f.company, kind, uuid.NewString(), map[string]string{}, time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		enqueue("campaign.send")
	}
	wait := func(signal chan bool, what string) {
		select {
		case <-signal:
		case <-time.After(10 * time.Second):
			t.Fatal(what + " never ran")
		}
	}
	for i := 0; i < 3; i++ {
		wait(started, "campaign")
	}
	enqueue("test.other")
	wait(ran, "bot")
}
