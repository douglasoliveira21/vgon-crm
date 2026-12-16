package services

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/evocrm/backend/internal/database"
	"github.com/evocrm/backend/internal/websocket"
	"github.com/google/uuid"
)

// botFixture runs real flows against a disposable PostgreSQL. Set
// TEST_DATABASE_URL to an empty database to enable these tests.
type botFixture struct {
	t                               *testing.T
	db                              *sql.DB
	engine                          *BotEngine
	company, channel, contact, conv string
}

func newBotFixture(t *testing.T, nodes, edges string) *botFixture {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := database.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	if err := os.Chdir("../.."); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)
	if err := database.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	hub := websocket.NewHub()
	go hub.Run()
	f := &botFixture{t: t, db: db, engine: NewBotEngine(db, hub, nil),
		company: uuid.NewString(), channel: uuid.NewString(), contact: uuid.NewString(), conv: uuid.NewString()}
	f.exec(`INSERT INTO companies (id, name, slug) VALUES ($1, 'Teste', $2)`, f.company, f.company)
	f.exec(`INSERT INTO channels (id, company_id, name, type, status, is_active) VALUES ($1, $2, 'Site', 'webchat', 'connected', true)`, f.channel, f.company)
	f.exec(`INSERT INTO contacts (id, company_id, name) VALUES ($1, $2, 'Cliente')`, f.contact, f.company)
	f.exec(`INSERT INTO conversations (id, company_id, contact_id, channel_id, status) VALUES ($1, $2, $3, $4, 'open')`, f.conv, f.company, f.contact, f.channel)
	f.exec(`INSERT INTO bot_flows (id, company_id, name, trigger_type, nodes, edges, is_active) VALUES ($1, $2, 'Fluxo', 'trigger_inbox_message', $3, $4, true)`,
		uuid.NewString(), f.company, nodes, edges)

	queue := NewJobQueue(db)
	f.engine.EnableDurableJobs(queue)
	ctx, cancel := context.WithCancel(context.Background())
	queue.Start(ctx, 2)
	t.Cleanup(func() { cancel(); time.Sleep(200 * time.Millisecond); db.Close() })
	return f
}

func (f *botFixture) exec(query string, args ...interface{}) {
	f.t.Helper()
	if _, err := f.db.Exec(query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *botFixture) say(message string) {
	f.engine.TriggerBot(f.company, f.conv, f.contact, f.channel, message, "", "")
}

func (f *botFixture) botMessages(fragment string) int {
	var count int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE conversation_id = $1 AND sender_type = 'bot' AND content LIKE '%' || $2 || '%'`, f.conv, fragment).Scan(&count); err != nil {
		f.t.Fatal(err)
	}
	return count
}

func (f *botFixture) status() string {
	var status string
	_ = f.db.QueryRow(`SELECT status FROM bot_executions WHERE conversation_id = $1 ORDER BY started_at DESC LIMIT 1`, f.conv).Scan(&status)
	return status
}

func (f *botFixture) eventually(what string, ok func() bool) {
	f.t.Helper()
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	f.t.Fatalf("timed out waiting for: %s (status %q)", what, f.status())
}

func flowJSON(v interface{}) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func flowNode(id, nodeType string, config map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{"id": id, "type": "default", "position": map[string]int{"x": 0, "y": 0},
		"data": map[string]interface{}{"nodeType": nodeType, "config": config}}
}

func flowEdge(id, source, target, label string) map[string]interface{} {
	return map[string]interface{}{"id": id, "source": source, "target": target, "label": label}
}

func TestFlowMenuRepeatsThenRoutes(t *testing.T) {
	f := newBotFixture(t, flowJSON([]interface{}{
		flowNode("t", "trigger_inbox_message", nil),
		flowNode("menu", "ask_options", map[string]interface{}{"question": "Qual setor?", "options": []string{"Suporte", "Comercial"}}),
		flowNode("s", "send_text", map[string]interface{}{"message": "SETOR SUPORTE"}),
		flowNode("c", "send_text", map[string]interface{}{"message": "SETOR COMERCIAL"}),
	}), flowJSON([]interface{}{
		flowEdge("edge_1", "t", "menu", ""), flowEdge("edge_2", "menu", "c", "Opção 2"), flowEdge("edge_3", "menu", "s", "Opção 1"),
	}))

	f.say("oi")
	f.eventually("menu waiting", func() bool { return f.status() == "waiting" })
	for i := 0; i < maxInvalidMenuAnswers+2; i++ {
		f.say("mensagem automática do outro sistema")
	}
	if got := f.botMessages("Não entendi"); got != maxInvalidMenuAnswers {
		t.Fatalf("menu repeated %d times, want %d", got, maxInvalidMenuAnswers)
	}
	f.say("*Ana - (Compras):*\n2")
	f.eventually("flow completed", func() bool { return f.status() == "completed" })
	if f.botMessages("SETOR COMERCIAL") != 1 || f.botMessages("SETOR SUPORTE") != 0 {
		t.Fatal("answer 2 did not reach Comercial exactly once")
	}
}

func TestFlowWaitResponseListensImmediately(t *testing.T) {
	f := newBotFixture(t, flowJSON([]interface{}{
		flowNode("t", "trigger_inbox_message", nil),
		flowNode("m", "send_text", map[string]interface{}{"message": "Digite algo"}),
		flowNode("w", "wait_response", map[string]interface{}{"timeout_minutes": 10}),
		flowNode("r", "send_text", map[string]interface{}{"message": "RECEBIDO"}),
	}), flowJSON([]interface{}{flowEdge("e1", "t", "m", ""), flowEdge("e2", "m", "w", ""), flowEdge("e3", "w", "r", "")}))

	f.say("oi")
	f.eventually("prompt sent", func() bool { return f.botMessages("Digite algo") == 1 })
	time.Sleep(300 * time.Millisecond)
	if got := f.status(); got != "waiting" {
		t.Fatalf("status right after the prompt = %q, want waiting", got)
	}
	// Two messages at once must advance the flow a single time.
	f.say("1")
	f.say("1")
	f.eventually("flow completed", func() bool { return f.status() == "completed" && f.botMessages("RECEBIDO") > 0 })
	time.Sleep(1500 * time.Millisecond)
	if got := f.botMessages("RECEBIDO"); got != 1 {
		t.Fatalf("reply sent %d times, want 1", got)
	}
}

func TestFlowLongDelayIsScheduled(t *testing.T) {
	f := newBotFixture(t, flowJSON([]interface{}{
		flowNode("t", "trigger_inbox_message", nil),
		flowNode("d", "wait_minutes", map[string]interface{}{"minutes": 30}),
		flowNode("r", "send_text", map[string]interface{}{"message": "DEPOIS"}),
	}), flowJSON([]interface{}{flowEdge("e1", "t", "d", ""), flowEdge("e2", "d", "r", "")}))

	f.say("oi")
	pending := `FROM durable_jobs WHERE company_id = $1 AND status = 'pending' AND payload ->> 'execution_id' IS NOT NULL`
	var minutes float64
	f.eventually("continuation scheduled", func() bool {
		return f.db.QueryRow(`SELECT EXTRACT(EPOCH FROM available_at - NOW()::timestamp)::float8 / 60 `+pending, f.company).Scan(&minutes) == nil
	})
	if minutes < 29 || minutes > 31 {
		t.Fatalf("continuation due in %.1f minutes, want 30", minutes)
	}

	// A restart must not run or duplicate a continuation already queued.
	if err := f.engine.ResumeDurableExecutions(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	if f.botMessages("DEPOIS") != 0 {
		t.Fatal("restart skipped the delay")
	}

	f.exec(`UPDATE durable_jobs SET available_at = NOW() WHERE company_id = $1 AND status = 'pending'`, f.company)
	f.eventually("flow completed", func() bool { return f.status() == "completed" })
	if got := f.botMessages("DEPOIS"); got != 1 {
		t.Fatalf("message after delay sent %d times, want 1", got)
	}
}

func TestFlowDelayStopsAfterHumanTakeover(t *testing.T) {
	f := newBotFixture(t, flowJSON([]interface{}{
		flowNode("t", "trigger_inbox_message", nil),
		flowNode("d", "wait_minutes", map[string]interface{}{"minutes": 30}),
		flowNode("r", "send_text", map[string]interface{}{"message": "DEPOIS"}),
	}), flowJSON([]interface{}{flowEdge("e1", "t", "d", ""), flowEdge("e2", "d", "r", "")}))

	f.say("oi")
	count := func() (n int) {
		f.db.QueryRow(`SELECT COUNT(*) FROM durable_jobs WHERE company_id = $1 AND payload ->> 'execution_id' IS NOT NULL`, f.company).Scan(&n)
		return
	}
	f.eventually("continuation scheduled", func() bool { return count() == 1 })
	f.engine.PauseBotForConversation(f.conv)
	f.exec(`UPDATE durable_jobs SET available_at = NOW() WHERE company_id = $1 AND status = 'pending'`, f.company)
	f.eventually("continuation consumed", func() bool { return count() == 0 })
	if f.botMessages("DEPOIS") != 0 || !strings.EqualFold(f.status(), "paused") {
		t.Fatal("bot kept talking after a human took over")
	}
}
