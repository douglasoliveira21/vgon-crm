package services

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/evocrm/backend/internal/config"
	"github.com/google/uuid"
)

func optionsFlow(trigger, question string) (string, string) {
	return flowJSON([]interface{}{
			flowNode("t", trigger, nil),
			flowNode("m", "ask_options", map[string]interface{}{"question": question, "options": []string{"A", "B"}}),
			flowNode("a", "send_text", map[string]interface{}{"message": "ESCOLHEU A"}),
		}), flowJSON([]interface{}{
			flowEdge("1", "t", "m", ""), flowEdge("2", "m", "a", "Opção 1"),
		})
}

func (f *botFixture) addFlow(trigger, nodes, edges string) string {
	id := uuid.NewString()
	f.exec(`INSERT INTO bot_flows (id, company_id, name, trigger_type, nodes, edges, is_active) VALUES ($1, $2, 'N', $3, $4, $5, true)`, id, f.company, trigger, nodes, edges)
	return id
}

func (f *botFixture) otherConversation(channel string) string {
	id := uuid.NewString()
	f.exec(`INSERT INTO conversations (id, company_id, contact_id, channel_id, status) VALUES ($1, $2, $3, $4, 'open')`, id, f.company, f.contact, channel)
	return id
}

func (f *botFixture) asked(conversation string) bool {
	return f.text(`SELECT COUNT(*) FROM messages WHERE conversation_id = $1 AND sender_type = 'bot'`, conversation) != "0"
}

func TestTurningOffAFlowFreesTheCustomer(t *testing.T) {
	for _, ended := range []bool{true, false} { // false: left behind before this fix
		nodes, edges := optionsFlow("trigger_inbox_message", "MENU 1")
		f := newBotFixture(t, nodes, edges)
		f.say("oi")
		f.eventually("first menu", func() bool { return f.status() == "waiting" })
		flow := f.text(`SELECT id FROM bot_flows WHERE company_id = $1`, f.company)
		f.exec(`UPDATE bot_flows SET is_active = false WHERE id = $1`, flow)
		if ended {
			EndWaitingExecutions(f.db, f.company, flow)
		}
		nodes, edges = optionsFlow("trigger_inbox_message", "MENU 2")
		f.addFlow("trigger_inbox_message", nodes, edges)
		f.say("oi")
		f.eventually("second menu", func() bool { return f.botMessages("MENU 2") == 1 })
	}
}

func TestAnswersStayInTheirChannel(t *testing.T) {
	nodes, edges := optionsFlow("trigger_inbox_message", "MENU")
	f := newBotFixture(t, nodes, edges)
	f.say("oi")
	f.eventually("menu", func() bool { return f.status() == "waiting" })
	channel := uuid.NewString()
	f.exec(`INSERT INTO channels (id, company_id, name, type, status, is_active) VALUES ($1, $2, 'B', 'webchat', 'connected', true)`, channel, f.company)
	other := f.otherConversation(channel)
	f.engine.TriggerBot(f.company, other, f.contact, channel, "1", "", "")
	f.eventually("menu in the other channel", func() bool { return f.asked(other) })
	if f.botMessages("ESCOLHEU A") != 0 {
		t.Fatal("the answer was taken from another channel")
	}
}

func TestClosingSurveyExpires(t *testing.T) {
	for _, age := range []string{"1 hour", "3 days"} {
		nodes, edges := optionsFlow("trigger_inbox_message", "MENU")
		f := newBotFixture(t, nodes, edges)
		f.addFlow("trigger_conversation_closed", flowJSON([]interface{}{
			flowNode("t", "trigger_conversation_closed", nil), flowNode("q", "ask_text", map[string]interface{}{"question": "NOTA?"}),
			flowNode("o", "send_text", map[string]interface{}{"message": "OBRIGADO"}),
		}), flowJSON([]interface{}{flowEdge("1", "t", "q", ""), flowEdge("2", "q", "o", "")}))
		f.exec(`UPDATE conversations SET status = 'resolved' WHERE id = $1`, f.conv)
		f.engine.TriggerConversationClosed(f.company, f.conv)
		f.eventually("survey", func() bool { return f.status() == "waiting" })
		f.exec(`UPDATE bot_executions SET started_at = NOW() - $2::interval WHERE conversation_id = $1`, f.conv, age)
		next := f.otherConversation(f.channel)
		f.engine.TriggerBot(f.company, next, f.contact, f.channel, "bom dia", "", "")
		if age == "1 hour" {
			f.eventually("thanks", func() bool { return f.botMessages("OBRIGADO") == 1 })
		} else {
			f.eventually("menu", func() bool { return f.asked(next) })
		}
	}
}

func TestOpeningBurstStartsTheMenuOnce(t *testing.T) {
	f, _ := glpiFixture(t, "ask_text")
	nodes, edges := optionsFlow("trigger_new_conversation", "MENU")
	f.exec(`UPDATE bot_flows SET trigger_type = 'trigger_new_conversation', nodes = $2, edges = $3 WHERE company_id = $1`, f.company, nodes, edges)
	f.engine.evo.botEngine = f.engine
	for i := 0; i < 6; i++ {
		phone := fmt.Sprintf("55118877%05d", i)
		go f.webhook(uuid.NewString(), phone, false, "oi")
		go f.webhook(uuid.NewString(), phone, false, "tudo bem?")
	}
	count := `SELECT COUNT(DISTINCT c.id) || '/' || COUNT(b.id) FROM conversations c JOIN contacts k ON k.id = c.contact_id
		LEFT JOIN bot_executions b ON b.conversation_id = c.id WHERE c.company_id = $1 AND k.phone LIKE '55118877%'`
	f.eventually("one menu each", func() bool { return f.text(count, f.company) == "6/6" })
	// Jobs left behind would be picked up by the workers of the next test.
	f.eventually("menus sent", func() bool {
		return f.text(`SELECT COUNT(*) FROM bot_executions b JOIN bot_flows w ON w.id = b.flow_id WHERE w.company_id = $1 AND b.status <> 'waiting'`, f.company) == "0"
	})
	if got := f.text(count, f.company); got != "6/6" {
		t.Fatalf("conversations/flows: %s", got)
	}
}

func TestEntitiesComeInPages(t *testing.T) {
	for _, total := range []int{0, 3, 100, 250} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var from, to int
			fmt.Sscanf(r.URL.Query().Get("range"), "%d-%d", &from, &to)
			page := []map[string]interface{}{}
			for i := from; i <= to && i < total; i++ {
				page = append(page, map[string]interface{}{"id": i + 1, "name": "E"})
			}
			w.Header().Set("Content-Range", fmt.Sprintf("%d-%d/%d", from, from+len(page)-1, total))
			if len(page) < total {
				w.WriteHeader(http.StatusPartialContent)
			}
			json.NewEncoder(w).Encode(page)
		}))
		entities, err := NewGLPIService(server.URL, "a").GetEntities("s")
		server.Close()
		if err != nil || len(entities) != total {
			t.Fatalf("%d entities: got %d, %v", total, len(entities), err)
		}
	}
}

func TestWhatsAppDownNoticeGoesAway(t *testing.T) {
	nodes, edges := optionsFlow("trigger_inbox_message", "MENU")
	f := newBotFixture(t, nodes, edges)
	down := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			w.WriteHeader(500)
			return
		}
		fmt.Fprint(w, `{"instance":{"state":"open"}}`)
	}))
	defer server.Close()
	f.exec(`DELETE FROM whatsapp_instances WHERE company_id <> $1`, f.company)
	f.exec(`INSERT INTO users (id, company_id, name, email, password_hash) VALUES ($1, $2, 'U', $3, 'x')`, uuid.NewString(), f.company, f.company+"@t")
	f.exec(`INSERT INTO whatsapp_instances (id, company_id, channel_id, instance_name, status) VALUES ($1, $2, $3, $4, 'connected')`, uuid.NewString(), f.company, f.channel, f.company)
	evolution := NewEvolutionService(&config.Config{EvolutionAPIURL: server.URL}, f.db, f.engine.wsHub)
	for i := 0; i < 3; i++ {
		for _, want := range []string{"1", "0"} {
			down = want == "1"
			evolution.monitorWhatsAppInstances()
			if got := f.text(`SELECT COUNT(*) FROM internal_announcements WHERE company_id = $1`, f.company); got != want {
				t.Fatalf("notices: got %s, want %s", got, want)
			}
		}
	}
}
