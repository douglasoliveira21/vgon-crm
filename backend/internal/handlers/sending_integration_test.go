package handlers

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func (e *env) conversationOn(channel, contact, status string) string {
	id := uuid.NewString()
	e.exec(`INSERT INTO conversations (id, company_id, contact_id, channel_id, status) VALUES ($1, $2, $3, $4, $5)`, id, e.company, contact, channel, status)
	return id
}

func TestWritingInResolvedConversations(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	channel, _ := e.whatsappChannel()
	contact := uuid.NewString()
	e.exec(`INSERT INTO contacts (id, company_id, name, phone) VALUES ($1, $2, 'C', '5511977776666')`, contact, e.company)
	old := e.conversationOn(channel, contact, "resolved")
	text := func(id string) int {
		status, _ := e.call(admin, "POST", "/api/conversations/"+id+"/messages/text", map[string]string{"content": "olá"})
		return status
	}
	e.want("write", text(old), 201)
	e.want("state", e.text(`SELECT status || (assigned_to IS NOT NULL) FROM conversations WHERE id = $1`, old), "in_progresstrue")

	e.exec(`UPDATE conversations SET status = 'resolved', assigned_to = NULL WHERE id = $1`, old)
	e.conversationOn(channel, contact, "open")
	e.want("write beside an open one", text(old), 409)
	status, _ := e.call(admin, "POST", "/api/conversations/"+old+"/reopen", nil)
	e.want("reopen beside an open one", status, 409)
	e.want("open conversations", e.text(`SELECT COUNT(*) FROM conversations WHERE contact_id = $1 AND status <> 'resolved'`, contact), "1")
}

func TestStartingTakesOverFromTheBot(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	channel, _ := e.whatsappChannel()
	contact, flow := uuid.NewString(), uuid.NewString()
	e.exec(`INSERT INTO contacts (id, company_id, name, phone) VALUES ($1, $2, 'C', '5511977776666')`, contact, e.company)
	conversation := e.conversationOn(channel, contact, "open")
	e.exec(`INSERT INTO bot_flows (id, company_id, name, trigger_type, nodes, edges) VALUES ($1, $2, 'F', 'x', '[{"id":"a"}]', '[]')`, flow, e.company)
	e.exec(`INSERT INTO bot_executions (id, flow_id, conversation_id, contact_id, status) VALUES ($1, $2, $3, $4, 'waiting')`, uuid.NewString(), flow, conversation, contact)
	status, id := e.start(admin, "5511977776666")
	e.want("start", status, 200)
	e.want("same conversation", id, conversation)
	e.want("bot", e.text(`SELECT status FROM bot_executions WHERE conversation_id = $1`, conversation), "paused")

	// Saving just the name keeps the rest of the flow.
	e.ok(admin, "PUT", "/api/bot-flows/"+flow, map[string]string{"name": "Novo"})
	e.ok(admin, "PUT", "/api/bot-flows/"+flow, map[string]interface{}{"trigger_value": 45})
	e.want("minutes", e.text(`SELECT trigger_value FROM bot_flows WHERE id = $1`, flow), "45")
	e.want("flow", e.text(`SELECT name || trigger_type || jsonb_array_length(nodes) FROM bot_flows WHERE id = $1`, flow), "Novox1")
}

func TestEmailChannels(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	token := oauthTokenResponse{AccessToken: "a1", RefreshToken: "r1", ExpiresIn: 60}
	channel, err := saveOAuthChannel(e.svc, e.company, "gmail", "loja@x.test", token)
	if err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE companies SET max_channels = 1 WHERE id = $1`, e.company)
	again, err := saveOAuthChannel(e.svc, e.company, "gmail", "Loja@x.test", oauthTokenResponse{AccessToken: "a2", ExpiresIn: 60})
	if err != nil || again != channel {
		t.Fatalf("reconnecting: %s %v, want %s", again, err, channel)
	}
	if _, err := saveOAuthChannel(e.svc, e.company, "gmail", "outra@x.test", token); err == nil {
		t.Fatal("the channel limit was ignored")
	}

	contact := uuid.NewString()
	e.exec(`INSERT INTO contacts (id, company_id, name, email) VALUES ($1, $2, 'C', 'c@x.test')`, contact, e.company)
	conversation := e.conversationOn(channel, contact, "open")
	for path, body := range map[string]map[string]string{"media": {"media_base64": "QQ==", "media_type": "document", "file_name": "a.txt"}, "audio": {"audio_base64": "QQ=="}} {
		status, out := e.call(admin, "POST", "/api/conversations/"+conversation+"/messages/"+path, body)
		if status != 400 || !strings.Contains(out["raw"].(string), "e-mail") {
			t.Fatalf("%s: %d %v", path, status, out["raw"])
		}
	}
	e.want("stored", e.text(`SELECT COUNT(*) FROM messages WHERE conversation_id = $1`, conversation), "0")

	e.exec(`INSERT INTO campaigns (id, company_id, channel_id, name, status) VALUES ($1, $2, $3, 'C', 'draft')`, uuid.NewString(), e.company, channel)
	e.ok(admin, "DELETE", "/api/channels/email/"+channel, nil)
}

func TestCampaignWaitsForWhatsApp(t *testing.T) {
	e := newEnv(t)
	old := campaignReconnectDelay
	campaignReconnectDelay = 100 * time.Millisecond
	defer func() { campaignReconnectDelay = old }()
	channel, instance := e.whatsappChannel()
	contact, campaign := uuid.NewString(), uuid.NewString()
	e.exec(`INSERT INTO contacts (id, company_id, name, phone) VALUES ($1, $2, 'C', '5511977776666')`, contact, e.company)
	e.exec(`INSERT INTO campaigns (id, company_id, channel_id, name, status, message_content, message_type) VALUES ($1, $2, $3, 'C', 'sending', 'oi {{nome}}', 'text')`, campaign, e.company, channel)
	e.exec(`INSERT INTO campaign_contacts (id, campaign_id, contact_id, status) VALUES (uuid_generate_v4(), $1, $2, 'pending')`, campaign, contact)
	e.exec(`UPDATE whatsapp_instances SET status = 'disconnected' WHERE instance_name = $1`, instance)
	run := func(limit time.Duration) {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		_ = runCampaignSender(ctx, e.svc, campaign, e.company, instance)
	}
	run(time.Second)
	state := `SELECT status || COALESCE(retry_count, 0) FROM campaign_contacts WHERE campaign_id = $1`
	e.want("while down", e.text(state, campaign), "pending0")
	e.exec(`UPDATE whatsapp_instances SET status = 'connected' WHERE instance_name = $1`, instance)
	run(2 * time.Second)
	e.want("after reconnecting", e.text(state, campaign), "sent0")
	e.want("text sent", e.text(`SELECT content FROM campaign_contact_messages WHERE campaign_id = $1`, campaign), "oi C")

	items, err := normalizeCampaignItems([]campaignMessageItem{{Type: "document", MediaURL: "/uploads/x.pdf", MediaFileName: "Tabela.pdf"}}, "", "", "", "", "", true, "")
	if err != nil || items[0].MediaFileName != "Tabela.pdf" {
		t.Fatalf("file name lost: %+v %v", items, err)
	}
}

func TestSmallValidations(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	for _, test := range []struct {
		method, path string
		body         map[string]interface{}
		want         int
	}{
		{"POST", "/api/teams", map[string]interface{}{"name": " "}, 400},
		{"PUT", "/api/teams/" + uuid.NewString(), map[string]interface{}{"name": "X"}, 404},
		{"POST", "/api/bot-flows", map[string]interface{}{"name": ""}, 400},
		{"POST", "/api/deals", map[string]interface{}{"title": "D", "value": -1}, 400},
		{"PUT", "/api/widgets/" + uuid.NewString(), map[string]interface{}{"name": "X"}, 404},
		{"GET", "/api/conversations?limit=-1&offset=-3", nil, 200},
		{"GET", "/api/contacts?limit=-1&offset=-3", nil, 200},
	} {
		status, out := e.call(admin, test.method, test.path, test.body)
		if status != test.want {
			t.Errorf("%s %s: %d %v, want %d", test.method, test.path, status, out["raw"], test.want)
		}
	}
}
