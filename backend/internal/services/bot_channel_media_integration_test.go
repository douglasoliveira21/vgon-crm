package services

import (
	"strings"
	"testing"
	"time"

	"github.com/evocrm/backend/internal/config"
	"github.com/evocrm/backend/internal/websocket"
	"github.com/google/uuid"
)

func TestInboxTriggerRespectsChannelType(t *testing.T) {
	for wanted, replies := range map[string]int{"whatsapp": 0, "webchat": 1, "any": 1} {
		f := newBotFixture(t, flowJSON([]interface{}{
			flowNode("t", "trigger_inbox_message", map[string]interface{}{"channel_type": wanted, "channel_id": ""}),
			flowNode("e", "send_text", map[string]interface{}{"message": "RESPOSTA"}),
		}), flowJSON([]interface{}{flowEdge("e1", "t", "e", "")}))
		f.say("oi")
		if replies > 0 {
			f.eventually(wanted, func() bool { return f.botMessages("RESPOSTA") == replies })
		} else if f.text(`SELECT COUNT(*) FROM bot_executions WHERE conversation_id = $1`, f.conv) != "0" {
			t.Fatalf("a flow for %s started on the site chat", wanted)
		}
	}
}

func TestBotFileReachesTheVisitor(t *testing.T) {
	f := newBotFixture(t, flowJSON([]interface{}{
		flowNode("t", "trigger_inbox_message", nil),
		flowNode("e", "send_document", map[string]interface{}{"media_url": "/uploads/a.pdf", "file_name": "tabela.pdf"}),
	}), flowJSON([]interface{}{flowEdge("e1", "t", "e", "")}))
	f.engine.evo = NewEvolutionService(&config.Config{JWTSecret: "test"}, f.db, f.engine.wsHub)
	visitor := &websocket.Client{ID: "v", UserID: "visitor", CompanyID: "widget", Send: make(chan []byte, 50)}
	f.engine.wsHub.Register(visitor)
	f.engine.wsHub.JoinRoom("v", "widget:"+f.conv)
	f.say("oi")
	select {
	case raw := <-visitor.Send:
		if !strings.Contains(string(raw), "/api/media/") || !strings.Contains(string(raw), "signature=") {
			t.Fatalf("the visitor got no link to the file: %s", raw)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("the visitor got nothing")
	}
	if got := f.text(`SELECT m.media_filename || ' ' || c.last_message_preview FROM messages m JOIN conversations c ON c.id = m.conversation_id WHERE c.id = $1`, f.conv); !strings.HasPrefix(got, "tabela.pdf ") || strings.Contains(got, "[document]") {
		t.Fatalf("stored: %s", got)
	}
}

func TestCampaignMessageIsShownOnce(t *testing.T) {
	f, _ := glpiFixture(t, "ask_text")
	campaign, recipient := uuid.NewString(), uuid.NewString()
	f.exec(`INSERT INTO campaigns (id, company_id, channel_id, name, message_content, status) VALUES ($1, $2, $3, 'c', 'PROMO', 'completed')`, campaign, f.company, f.channel)
	f.exec(`INSERT INTO campaign_contacts (id, campaign_id, contact_id, status) VALUES ($1, $2, $3, 'sent')`, recipient, campaign, f.contact)
	f.exec(`INSERT INTO campaign_contact_messages (id, campaign_id, campaign_contact_id, external_id, status, content, message_type) VALUES ($1, $2, $3, $4, 'sent', 'PROMO', 'text')`,
		uuid.NewString(), campaign, recipient, uuid.NewString())
	done := make(chan bool)
	for i := 0; i < 8; i++ {
		go func() { f.engine.evo.importCampaignMessages(f.company, f.contact, f.conv); done <- true }()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	if got := f.botMessages("PROMO"); got != 1 {
		t.Fatalf("shown %d times", got)
	}
}
