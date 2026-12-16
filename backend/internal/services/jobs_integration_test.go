package services

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Resuming a campaign while its previous run is stopping must run it again.
func TestCampaignResumedWhileStoppingRunsAgain(t *testing.T) {
	f := newBotFixture(t, "[]", "[]")
	queue := NewJobQueue(f.db)
	key, runs := uuid.NewString(), 0
	enqueue := func() {
		if _, err := queue.Enqueue(f.company, "campaign.send", key, map[string]string{}, time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	queue.Register("campaign.send", func(context.Context, json.RawMessage) error {
		if runs++; runs == 1 {
			enqueue()
		}
		return nil
	})
	f.exec(`DELETE FROM durable_jobs`)
	enqueue()
	for i := 0; i < 3; i++ {
		_ = queue.processOne(context.Background())
	}
	var status string
	if err := f.db.QueryRow(`SELECT status FROM durable_jobs WHERE idempotency_key = $1`, key).Scan(&status); err != nil || runs != 2 || status != "completed" {
		t.Fatalf("runs=%d status=%s err=%v", runs, status, err)
	}
}
