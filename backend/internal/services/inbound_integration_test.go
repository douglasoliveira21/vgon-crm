package services

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evocrm/backend/internal/config"
	"github.com/google/uuid"
)

type object = map[string]interface{}

func TestSpecialMessagesBecomeReadable(t *testing.T) {
	for name, test := range map[string]struct {
		message object
		kind    string
		want    string
	}{
		"location": {object{"locationMessage": object{"degreesLatitude": -23.5, "degreesLongitude": -46.6, "name": "Loja"}}, "text", "https://www.google.com/maps?q=-23.500000,-46.600000"},
		"contact":  {object{"contactMessage": object{"displayName": "Ana", "vcard": "BEGIN:VCARD\nitem1.TEL;waid=5511:+55 11 98888-7777\nEND:VCARD"}}, "text", "Ana\n+55 11 98888-7777"},
		"contacts": {object{"contactsArrayMessage": object{"contacts": []interface{}{object{"displayName": "Ana"}, object{"displayName": "Beto"}}}}, "text", "Beto"},
		"poll":     {object{"pollCreationMessageV3": object{"name": "Dia?", "options": []interface{}{object{"optionName": "Seg"}}}}, "text", "Dia?\n• Seg"},
		"round":    {object{"ptvMessage": object{"url": "u"}}, "video", ""},
		"document": {object{"documentWithCaptionMessage": object{"message": object{"documentMessage": object{"fileName": "a.pdf", "caption": "o contrato", "url": "u"}}}}, "document", "o contrato"},
		"menu":     {object{"listMessage": object{"description": "Escolha"}}, "text", "Escolha"},
	} {
		kind, content, _ := extractMessageContent(test.message)
		if kind != test.kind || !strings.Contains(content, test.want) {
			t.Errorf("%s: got %q %q", name, kind, content)
		}
	}
	if _, content, _ := extractMessageContent(object{"reactionMessage": object{"text": "👍"}}); content != "" {
		t.Errorf("a reaction became a message: %q", content)
	}
}

func TestHoursAcrossMidnight(t *testing.T) {
	for _, test := range []struct {
		clock, start, end string
		want              bool
	}{
		{"23:30", "22:00", "06:00", true}, {"05:59", "22:00", "06:00", true}, {"06:00", "22:00", "06:00", false}, {"12:00", "22:00", "06:00", false},
		{"08:00", "08:00", "18:00", true}, {"18:00", "08:00", "18:00", false}, {"03:00", "00:00", "00:00", true},
	} {
		now, _ := time.Parse("15:04", test.clock)
		if got := withinHours(now, test.start, test.end); got != test.want {
			t.Errorf("%s in %s-%s: %v", test.clock, test.start, test.end, got)
		}
	}
}

func TestContactFieldValue(t *testing.T) {
	for _, test := range [][3]string{
		{"phone", "meu número é (11) 98765-4321, pode ligar", "5511987654321"}, {"phone", "não tenho telefone", ""}, {"phone", "ligue 2 vezes", ""},
		{"email", "é ana@x.com.br obrigada", "ana@x.com.br"}, {"email", "não tenho", ""}, {"name", " Ana ", "Ana"},
		{"city", strings.Repeat("é", 300), strings.Repeat("é", 255)},
	} {
		if got := contactFieldValue(test[0], test[1]); got != test[2] {
			t.Errorf("%s %q: got %q", test[0], test[1], got)
		}
	}
}

func (f *botFixture) webhook(id, phone string, fromMe bool, text string) {
	f.engine.evo.HandleWebhook(f.company, object{"event": "messages.upsert", "data": object{
		"key": object{"id": id, "remoteJid": phone + "@s.whatsapp.net", "fromMe": fromMe}, "message": object{"conversation": text},
	}})
}

func TestMessagesArrivingTogether(t *testing.T) {
	f, _ := glpiFixture(t, "send_text")
	together := func(send func(i int)) {
		var wait sync.WaitGroup
		for i := 0; i < 8; i++ {
			wait.Add(1)
			go func(i int) { defer wait.Done(); send(i) }(i)
		}
		wait.Wait()
	}
	together(func(i int) { f.webhook(uuid.NewString(), "5511988887777", false, fmt.Sprint("m", i)) })
	query := `SELECT COUNT(DISTINCT c.id) || '/' || COUNT(m.id) FROM contacts co JOIN conversations c ON c.contact_id = co.id
		JOIN messages m ON m.conversation_id = c.id AND m.sender_type = 'contact' WHERE co.company_id = $1 AND co.phone = $2`
	if got := f.text(query, f.company, "5511988887777"); got != "1/8" {
		t.Fatalf("conversations/messages: %s", got)
	}
	same := uuid.NewString()
	together(func(int) { f.webhook(same, "5511988887777", false, "repetida") })
	if got := f.text(query, f.company, "5511988887777"); got != "1/9" {
		t.Fatalf("after repeated deliveries: %s", got)
	}
}

func TestReplyTypedOnThePhone(t *testing.T) {
	f, _ := glpiFixture(t, "ask_text")
	f.engine.evo.phoneReplyDelay = 300 * time.Millisecond
	f.engine.evo.botEngine = f.engine
	f.exec(`UPDATE contacts SET phone = '5511999990000' WHERE id = $1`, f.contact)
	f.exec(`INSERT INTO bot_executions (id, flow_id, conversation_id, contact_id, status) SELECT $1, id, $2, $3, 'waiting' FROM bot_flows WHERE company_id = $4`,
		uuid.NewString(), f.conv, f.contact, f.company)

	// The CRM stores its own message a moment after WhatsApp echoes it.
	own := uuid.NewString()
	f.webhook(own, "5511999990000", true, "enviada pelo sistema")
	f.exec(`INSERT INTO messages (id, conversation_id, company_id, sender_type, content, external_id) VALUES ($1, $2, $3, 'user', 'enviada pelo sistema', $4)`, uuid.NewString(), f.conv, f.company, own)
	time.Sleep(700 * time.Millisecond)
	count := `SELECT COUNT(*)::text FROM messages WHERE company_id = $1 AND sender_type = 'user'`
	if got := f.text(count, f.company); got != "1" || f.status() != "waiting" {
		t.Fatalf("the echo of the CRM's message counted as a reply: %s, %s", got, f.status())
	}

	f.webhook(uuid.NewString(), "5511999990000", true, "respondi do celular")
	f.eventually("phone reply", func() bool { return f.text(count, f.company) == "2" })
	if got := f.text(`SELECT metadata ->> 'sender_name' FROM messages WHERE company_id = $1 AND content = 'respondi do celular'`, f.company); got != phoneReplySender {
		t.Fatalf("sender: %q", got)
	}
	if f.status() != "paused" {
		t.Fatalf("the bot went on: %s", f.status())
	}
	f.webhook(uuid.NewString(), "5511999990000", false, "obrigado")
	time.Sleep(500 * time.Millisecond)
	if got := f.text(`SELECT COUNT(*)::text FROM bot_executions WHERE conversation_id = $1`, f.conv); got != "1" {
		t.Fatalf("the bot answered over the person on the phone (%s executions)", got)
	}

	// Private talks from that phone stay out.
	f.webhook(uuid.NewString(), "5511911112222", true, "particular")
	time.Sleep(700 * time.Millisecond)
	if got := f.text(`SELECT COUNT(*)::text FROM messages WHERE company_id = $1 AND content = 'particular'`, f.company); got != "0" {
		t.Fatal("a private message was recorded")
	}
}

func TestLogoutRaisesOneAlert(t *testing.T) {
	f, _ := glpiFixture(t, "send_text")
	f.exec(`INSERT INTO users (id, company_id, name, email, password_hash) VALUES ($1, $2, 'U', $3, 'x')`, uuid.NewString(), f.company, uuid.NewString()+"@x.test")
	logout := object{"event": "connection.update", "data": object{"state": "close", "statusReason": float64(401)}}
	alerts := func() string {
		return f.text(`SELECT COUNT(*)::text FROM internal_announcements WHERE company_id = $1`, f.company)
	}
	f.engine.evo.HandleWebhook(f.company, logout)
	f.engine.evo.HandleWebhook(f.company, logout)
	if got := alerts(); got != "1" {
		t.Fatalf("alerts: %s", got)
	}
	f.exec(`UPDATE whatsapp_instances SET status = 'connected', disconnected_alerted_at = NULL WHERE company_id = $1`, f.company)
	if err := f.engine.evo.DisconnectInstance(f.company); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE whatsapp_instances SET status = 'connected' WHERE company_id = $1`, f.company) // webhook before the answer
	f.engine.evo.HandleWebhook(f.company, logout)
	if got := alerts(); got != "1" {
		t.Fatalf("alert for a requested disconnect: %s", got)
	}
}

func TestInactivityReminderBesideTheMenu(t *testing.T) {
	f := newBotFixture(t, flowJSON([]interface{}{
		flowNode("t", "trigger_inbox_message", nil), flowNode("m", "ask_options", object{"question": "MENU", "options": []interface{}{"Vendas", "Suporte"}}),
		flowNode("a", "send_text", object{"message": "ESCOLHEU VENDAS"}), flowNode("b", "send_text", object{"message": "ESCOLHEU SUPORTE"}),
	}), flowJSON([]interface{}{flowEdge("e1", "t", "m", ""), flowEdge("e2", "m", "a", "Opção 1"), flowEdge("e3", "m", "b", "Opção 2")}))
	f.exec(`INSERT INTO bot_flows (id, company_id, name, trigger_type, nodes, edges, is_active) VALUES ($1, $2, 'Lembrete', 'trigger_client_inactivity', $3, $4, true)`,
		uuid.NewString(), f.company, flowJSON([]interface{}{
			flowNode("t", "trigger_client_inactivity", object{"inactivity_minutes": 10}), flowNode("r", "send_text", object{"message": "AINDA ESTÁ AÍ"}),
		}), flowJSON([]interface{}{flowEdge("e1", "t", "r", "")}))
	f.exec(`INSERT INTO messages (id, conversation_id, company_id, sender_type, content, created_at) VALUES ($1, $2, $3, 'contact', 'oi', NOW() - INTERVAL '1 hour')`, uuid.NewString(), f.conv, f.company)
	f.say("oi")
	f.eventually("menu", func() bool { return f.botMessages("MENU") == 1 && f.status() == "waiting" })
	age := func() {
		f.exec(`UPDATE messages SET created_at = created_at - INTERVAL '30 minutes' WHERE conversation_id = $1 AND sender_type = 'bot'`, f.conv)
		f.engine.TriggerClientInactivityFlows()
	}
	age()
	f.eventually("reminder", func() bool { return f.botMessages("AINDA ESTÁ AÍ") == 1 && f.status() == "completed" })
	age()
	time.Sleep(1500 * time.Millisecond)
	if got := f.botMessages("AINDA ESTÁ AÍ"); got != 1 {
		t.Fatalf("reminders in one silence: %d", got)
	}
	f.say("2")
	f.eventually("menu answer after the reminder", func() bool { return f.botMessages("ESCOLHEU SUPORTE") == 1 })
}

func TestCNPJQuestionHasAWayOut(t *testing.T) {
	for _, answer := range []string{"não tenho", "Sair", "quero falar com atendente", "0", "cancelar."} {
		if !wantsOutOfGLPI("cnpj_lookup", answer) {
			t.Errorf("%q keeps the customer stuck", answer)
		}
	}
	for step, answer := range map[string]string{"ask_description": "não tenho acesso", "ask_title": "Sem acesso", "ask_full_name": "Ana", "ask_entity": "não sei se é 11222333000181", "confirm_entity": "0"} {
		if wantsOutOfGLPI(step, answer) {
			t.Errorf("%s: %q ended the flow", step, answer)
		}
	}
	f, _ := glpiFixture(t, "glpi_check_cnpj")
	f.sayOnWhatsApp("oi")
	f.eventually("question", func() bool { return f.status() == "external_wait" })
	flow := f.text(`SELECT id FROM bot_flows WHERE company_id = $1`, f.company)
	if f.engine.reserveExecution(flow, f.conv, f.contact, false) {
		t.Fatal("another flow started in the middle of the CNPJ question")
	}
	f.tellGLPI("não tenho")
	f.eventually("flow goes on", func() bool { return f.botMessages("SEGUIU") == 1 })
}

func TestTakeoverIsNotUndone(t *testing.T) {
	f := newBotFixture(t, "[]", "[]")
	exec := uuid.NewString()
	f.exec(`INSERT INTO bot_executions (id, flow_id, conversation_id, contact_id, status) SELECT $1, id, $2, $3, 'paused' FROM bot_flows WHERE company_id = $4`, exec, f.conv, f.contact, f.company)
	f.engine.markExecutionWaiting(exec, "n")
	f.engine.markExecutionExternalWait(exec, "n")
	if f.status() != "paused" {
		t.Fatalf("status: %s", f.status())
	}
}

func TestCampaignShowsInTheConversation(t *testing.T) {
	f, _ := glpiFixture(t, "send_text")
	f.exec(`UPDATE contacts SET phone = '5511999990000' WHERE id = $1`, f.contact)
	campaign, recipient := uuid.NewString(), uuid.NewString()
	f.exec(`INSERT INTO campaigns (id, company_id, channel_id, name, status) VALUES ($1, $2, $3, 'C', 'sending')`, campaign, f.company, f.channel)
	f.exec(`INSERT INTO campaign_contacts (id, campaign_id, contact_id, status, sent_at) VALUES ($1, $2, $3, 'sent', NOW())`, recipient, campaign, f.contact)
	send := func(text string) {
		f.exec(`INSERT INTO campaign_contact_messages (id, campaign_id, campaign_contact_id, external_id, content) VALUES ($1, $2, $3, $4, $5)`, uuid.NewString(), campaign, recipient, uuid.NewString(), text)
		f.engine.evo.ShowCampaignMessages(recipient)
	}
	send("PROMO 1")
	f.engine.evo.ShowCampaignMessages(recipient)
	if got := f.botMessages("PROMO 1"); got != 1 {
		t.Fatalf("in the open conversation: %d", got)
	}
	f.exec(`UPDATE conversations SET status = 'resolved' WHERE id = $1`, f.conv)
	send("PROMO 2")
	if got := f.text(`SELECT COUNT(*)::text FROM conversations WHERE company_id = $1`, f.company); got != "1" {
		t.Fatal("the campaign opened a conversation")
	}
	f.webhook(uuid.NewString(), "5511999990000", false, "quero")
	if got := f.text(`SELECT string_agg(m.content, '>' ORDER BY m.created_at) FROM messages m JOIN conversations c ON c.id = m.conversation_id WHERE c.company_id = $1 AND c.status = 'open'`, f.company); !strings.HasPrefix(got, "PROMO 2>quero") {
		t.Fatalf("new conversation: %q", got)
	}
}

func TestPhotoSyncReachesEveryone(t *testing.T) {
	f := newBotFixture(t, "[]", "[]")
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	evo := NewEvolutionService(&config.Config{EvolutionAPIURL: server.URL}, f.db, f.engine.wsHub)
	evo.photoSyncPause = 0
	f.exec(`INSERT INTO contacts (id, company_id, name, phone, updated_at) SELECT uuid_generate_v4(), $1, 'C', '55119000' || (10000 + n), NOW() - INTERVAL '1 year' FROM generate_series(1, 120) n`, f.company)
	evo.SyncAllContactPhotos("i", f.company)
	evo.SyncAllContactPhotos("i", f.company)
	if got := f.text(`SELECT COUNT(photo_checked_at) || '/' || COUNT(*) FILTER (WHERE updated_at > NOW() - INTERVAL '1 day') FROM contacts WHERE company_id = $1 AND phone IS NOT NULL`, f.company); got != "120/0" {
		t.Fatalf("checked/renewed: %s", got)
	}
}

func TestEmailBodyAndTimeout(t *testing.T) {
	raw := buildRawEmail("a@x.y", "b@x.y", "S", strings.Repeat("ação ", 900), "")
	for _, line := range strings.Split(raw, "\r\n") {
		if len(line) > 998 {
			t.Fatalf("line with %d bytes", len(line))
		}
	}
	message, err := parseRawEmail(1, []byte(raw))
	if err != nil || strings.TrimSpace(message.Body) != strings.TrimSpace(strings.Repeat("ação ", 900)) {
		t.Fatalf("the text did not survive: %v", err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	old := smtpTimeout
	smtpTimeout = time.Second
	defer func() { smtpTimeout = old }()
	started := time.Now()
	_, err = sendSMTPReply(EmailChannelSettings{SMTPHost: "127.0.0.1", SMTPPort: listener.Addr().(*net.TCPAddr).Port, Username: "a@x.y", Password: "p"}, "b@x.y", "S", "c", "")
	if err == nil || time.Since(started) > 5*time.Second {
		t.Fatalf("silent server: %v after %s", err, time.Since(started))
	}
}

func TestSyncKeepsSettingsSavedMeanwhile(t *testing.T) {
	f := newBotFixture(t, "[]", "[]")
	service := NewEmailService(f.db, f.engine.wsHub, &config.Config{JWTSecret: "s"})
	before := EmailChannelSettings{Provider: "imap", IMAPHost: "h", Username: "u", Mailbox: "INBOX", Password: "velha", SMTPHost: "antigo", LastUID: 5}
	saved := before
	saved.Password, saved.SMTPHost = "nova", "novo"
	raw, _ := MarshalEmailSettings(saved, "s")
	f.exec(`UPDATE channels SET type = 'email', settings = $1 WHERE id = $2`, raw, f.channel)
	service.saveProgress(f.company, f.channel, before, before, 9, "error")
	got, err := parseEmailSettings([]byte(f.text(`SELECT settings::text FROM channels WHERE id = $1`, f.channel)), "s")
	if err != nil || got.Password != "nova" || got.SMTPHost != "novo" || got.LastUID != 9 {
		t.Fatalf("settings: %+v %v", got, err)
	}
	if status := f.text(`SELECT status FROM channels WHERE id = $1`, f.channel); status != "connected" {
		t.Fatalf("status of the old password: %s", status)
	}
}

func TestMessagesWithInvisibleCharactersArrive(t *testing.T) {
	f, _ := glpiFixture(t, "send_text")
	f.webhook("NUL1", "5511977776666", false, "oi\x00tudo bem")
	f.eventually("stored", func() bool {
		return f.text(`SELECT COUNT(*) FROM messages WHERE company_id = $1 AND external_id = 'NUL1' AND content = 'oitudo bem'`, f.company) == "1"
	})
}
