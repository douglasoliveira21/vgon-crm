package handlers

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/evocrm/backend/internal/websocket"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

func (e *env) contactWithPhone(phone string) string {
	id := uuid.NewString()
	e.exec(`INSERT INTO contacts (id, company_id, name, phone) VALUES ($1, $2, 'C', $3)`, id, e.company, phone)
	return id
}

func TestBlockedVisitorCannotWrite(t *testing.T) {
	e := newEnv(t)
	widget := uuid.NewString()
	e.exec(`INSERT INTO widgets (id, company_id, name, is_active) VALUES ($1, $2, 'Site', true)`, widget, e.company)
	write := func(token string) (int, string) {
		status, out := e.call("", "POST", "/api/widget/"+widget+"/message", fiber.Map{"visitor_id": "v", "name": "V", "message": "oi"}, "X-Widget-Session", token)
		return status, fmt.Sprint(out["session_token"])
	}
	status, token := write("")
	e.want("first message", status, 200)
	status, token = write(token)
	e.want("second message", status, 200)
	e.want("same conversation", e.text(`SELECT COUNT(*) FROM conversations WHERE company_id = $1`, e.company), "1")
	e.exec(`UPDATE contacts SET is_blocked = true WHERE company_id = $1`, e.company)
	status, _ = write(token)
	e.want("blocked", status, 403)
	e.want("messages", e.text(`SELECT COUNT(*) FROM messages WHERE company_id = $1`, e.company), "2")
}

func TestHandingOverResolvedConversations(t *testing.T) {
	e := newEnv(t)
	admin, agent := e.user("admin"), e.user("agent")
	channel, _ := e.whatsappChannel()
	contact := e.contactWithPhone("5511977776666")
	old := e.conversationOn(channel, contact, "resolved")
	current := e.conversationOn(channel, contact, "open")
	for _, action := range []string{"assign", "transfer"} {
		hand := func(id string) int {
			status, _ := e.call(admin, "POST", "/api/conversations/"+id+"/"+action, fiber.Map{"user_id": agent})
			return status
		}
		e.want(action+" beside an open one", hand(old), 409)
		e.want(action+" the open one", hand(current), 200)
	}
	e.exec(`UPDATE conversations SET status = 'resolved' WHERE id = $1`, current)
	e.ok(admin, "POST", "/api/conversations/"+old+"/assign", fiber.Map{"user_id": agent})
	e.want("taken up again", e.text(`SELECT status FROM conversations WHERE id = $1`, old), "in_progress")
}

func TestSavingAFlowTurnedOff(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	body := fiber.Map{"name": "f", "trigger_type": "new_conversation", "nodes": []fiber.Map{{"id": "t", "type": "trigger_new_conversation"}}, "edges": []fiber.Map{}}
	id := e.ok(admin, "POST", "/api/bot-flows", body)["id"].(string)
	state := func() string {
		return e.text(`SELECT is_active || ' ' || lifecycle_status FROM bot_flows WHERE id = $1`, id)
	}
	save := func(active interface{}) {
		body["is_active"] = active
		e.ok(admin, "PUT", "/api/bot-flows/"+id, body)
	}
	save(true)
	e.want("saving does not publish", state(), "false draft")
	e.ok(admin, "POST", "/api/bot-flows/"+id+"/publish", nil)
	save(nil)
	e.want("draft of a running flow", state(), "true published_with_draft")
	save(false)
	e.want("turned off", state(), "false draft")
}

func TestDeletingAUserKeepsTheCompanysWork(t *testing.T) {
	e := newEnv(t)
	root, author := e.user("super-admin"), e.user("admin")
	channel, _ := e.whatsappChannel()
	conversation := e.conversationOn(channel, e.contactWithPhone("5511977776666"), "in_progress")
	e.exec(`UPDATE conversations SET assigned_to = $1 WHERE id = $2`, author, conversation)
	e.ok(author, "POST", "/api/announcements", fiber.Map{"title": "Aviso", "content": "Reunião"})
	e.ok(root, "DELETE", "/api/admin/users/"+author, nil)
	e.want("conversation", e.text(`SELECT status || COALESCE(assigned_to::text, '') FROM conversations WHERE id = $1`, conversation), "open")
	if got := fmt.Sprint(e.ok(root, "GET", "/api/announcements", nil)["raw"]); !strings.Contains(got, "Reunião") {
		t.Fatalf("announcements: %s", got)
	}
}

func TestEmailsIdentifyOnePerson(t *testing.T) {
	e := newEnv(t)
	root := e.user("super-admin")
	e.exec(`UPDATE companies SET max_users = 50 WHERE id = $1`, e.company)
	mail := uuid.NewString() + "@example.test"
	path := "/api/admin/tenants/" + e.company + "/users"
	id := e.ok(root, "POST", path, fiber.Map{"name": "n", "email": " " + strings.ToUpper(mail) + " ", "password": "abcdefgh1", "role": "agent"})["id"].(string)
	e.ok("", "POST", "/api/auth/login", fiber.Map{"email": mail + " ", "password": "abcdefgh1"})
	tenant := func(email, password string) int {
		status, _ := e.call(root, "POST", "/api/admin/tenants", fiber.Map{"company_name": "X", "admin_email": email, "admin_password": password})
		return status
	}
	e.want("repeated e-mail", tenant(mail, "abcdefgh1"), 409)
	e.want("short password", tenant("outro"+mail, "1"), 400)
	e.want("new company", tenant("outro"+mail, "abcdefgh1"), 201)
	status, _ := e.call(root, "PUT", "/api/admin/users/"+id, fiber.Map{"email": " OUTRO" + mail})
	e.want("changing to somebody else's", status, 409)
	e.ok(root, "PUT", "/api/admin/users/"+id, fiber.Map{"email": mail, "name": "novo"})
}

func TestCampaignWithoutItsWhatsApp(t *testing.T) {
	e := newEnv(t)
	delay := campaignReconnectDelay
	campaignReconnectDelay = 50 * time.Millisecond
	defer func() { campaignReconnectDelay = delay }()
	channel, instance := e.whatsappChannel()
	create := func(channel interface{}) string {
		id := uuid.NewString()
		e.exec(`INSERT INTO campaigns (id, company_id, channel_id, name, message_content, status) VALUES ($1, $2, $3, 'c', 'oi', 'sending')`, id, e.company, channel)
		e.exec(`INSERT INTO campaign_contacts (id, campaign_id, contact_id, status) VALUES ($1, $2, $3, 'pending')`, uuid.NewString(), id, e.contactWithPhone("55119"+fmt.Sprint(10000000+time.Now().UnixNano()%89999999)))
		return id
	}
	run := func(id string, wait time.Duration) string {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		_ = runCampaignSender(ctx, e.svc, id, e.company, "antiga")
		return e.text(`SELECT c.status || ' ' || cc.status FROM campaigns c JOIN campaign_contacts cc ON cc.campaign_id = c.id WHERE c.id = $1`, id)
	}
	e.want("removed", run(create(nil), 5*time.Second), "paused pending")
	e.want("recreated in the same channel", run(create(channel), 2*time.Second), "sending sent")
	e.exec(`UPDATE whatsapp_instances SET status = 'disconnected' WHERE instance_name = $1`, instance)
	e.want("only disconnected", run(create(channel), time.Second), "sending pending")
}

func TestDeletedCampaignMessageStaysDeleted(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	channel, _ := e.whatsappChannel()
	contact := e.contactWithPhone("5511977776666")
	conversation := e.conversationOn(channel, contact, "open")
	campaign, recipient := uuid.NewString(), uuid.NewString()
	e.exec(`INSERT INTO campaigns (id, company_id, channel_id, name, message_content, status) VALUES ($1, $2, $3, 'c', 'PROMO', 'completed')`, campaign, e.company, channel)
	e.exec(`INSERT INTO campaign_contacts (id, campaign_id, contact_id, status) VALUES ($1, $2, $3, 'sent')`, recipient, campaign, contact)
	e.exec(`INSERT INTO campaign_contact_messages (id, campaign_id, campaign_contact_id, external_id, status, content, message_type) VALUES ($1, $2, $3, $4, 'sent', 'PROMO', 'text')`,
		uuid.NewString(), campaign, recipient, uuid.NewString())
	count := func() string { return e.text(`SELECT COUNT(*) FROM messages WHERE conversation_id = $1`, conversation) }
	e.svc.Evolution.ShowCampaignMessages(recipient)
	e.want("shown", count(), "1")
	e.ok(admin, "DELETE", "/api/conversations/"+conversation+"/messages/"+e.text(`SELECT id FROM messages WHERE conversation_id = $1`, conversation), nil)
	e.svc.Evolution.ShowCampaignMessages(recipient)
	e.want("after deleting", count(), "0")
}

func TestEmailCampaignStaysOutOfTheQueue(t *testing.T) {
	e := newEnv(t)
	admin, channel, contact := e.user("admin"), uuid.NewString(), uuid.NewString()
	e.exec(`INSERT INTO channels (id, company_id, name, type, status, is_active) VALUES ($1, $2, 'E', 'email', 'connected', true)`, channel, e.company)
	e.exec(`INSERT INTO contacts (id, company_id, name, email) VALUES ($1, $2, 'C', 'c@example.test')`, contact, e.company)
	if err := recordEmailCampaignMessage(e.db, e.company, channel, admin, emailCampaignRecipient{ID: contact, Email: "c@example.test"}, "Assunto", "Texto", "x"+contact, "job"); err != nil {
		t.Fatal(err)
	}
	e.want("conversation", e.text(`SELECT status || (resolved_at IS NULL) FROM conversations WHERE contact_id = $1`, contact), "resolvedtrue")
	whatsapp, _ := e.whatsappChannel()
	status, _ := e.call(admin, "POST", "/api/campaigns/email/send", fiber.Map{"channel_id": whatsapp, "subject": "a", "content": "b", "send_to_all": true})
	e.want("through a WhatsApp channel", status, 400)
}

func TestFilesAreAnnouncedToTheTeam(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	channel, _ := e.whatsappChannel()
	conversation := e.conversationOn(channel, e.contactWithPhone("5511977776666"), "open")
	screen := &websocket.Client{ID: "s", UserID: admin, CompanyID: e.company, RoleSlug: "admin", Send: make(chan []byte, 50)}
	e.svc.WSHub.Register(screen)
	e.ok(admin, "POST", "/api/conversations/"+conversation+"/messages/media", fiber.Map{"media_base64": "data:text/plain;base64,b2xh", "media_type": "document", "file_name": "nota.txt"})
	time.Sleep(200 * time.Millisecond)
	for len(screen.Send) > 0 {
		if raw := string(<-screen.Send); strings.Contains(raw, "new_message") && strings.Contains(raw, "nota.txt") && strings.Contains(raw, "/api/media/") {
			return
		}
	}
	t.Fatal("the file was not announced")
}

func TestAnonymizingForgetsCampaignTexts(t *testing.T) {
	e := newEnv(t)
	contact, campaign, recipient := e.contactWithPhone("5511977776666"), uuid.NewString(), uuid.NewString()
	e.exec(`UPDATE contacts SET updated_at = NOW() - INTERVAL '100 days' WHERE id = $1`, contact)
	e.exec(`INSERT INTO campaigns (id, company_id, name, message_content, status) VALUES ($1, $2, 'c', 'oi', 'completed')`, campaign, e.company)
	e.exec(`INSERT INTO campaign_contacts (id, campaign_id, contact_id, status) VALUES ($1, $2, $3, 'sent')`, recipient, campaign, contact)
	e.exec(`INSERT INTO campaign_contact_messages (id, campaign_id, campaign_contact_id, external_id, status, content, message_type) VALUES ($1, $2, $3, $4, 'sent', 'Olá Maria', 'text')`, uuid.NewString(), campaign, recipient, uuid.NewString())
	e.exec(`INSERT INTO data_retention_policies (id, company_id, resource_type, retention_days, is_active) VALUES ($1, $2, 'inactive_contacts', 30, true)`, uuid.NewString(), e.company)
	if err := runRetentionPolicy(context.Background(), e.db, e.company); err != nil {
		t.Fatal(err)
	}
	e.want("contact and text", e.text(`SELECT c.name || COALESCE(m.content, '') FROM campaign_contact_messages m JOIN campaign_contacts r ON r.id = m.campaign_contact_id JOIN contacts c ON c.id = r.contact_id WHERE r.id = $1`, recipient), "Contato anonimizado")
}

func TestSmallFormsAnswerTheTruth(t *testing.T) {
	e := newEnv(t)
	admin, root, gone := e.user("admin"), e.user("super-admin"), uuid.NewString()
	for path, body := range map[string]fiber.Map{
		"funnels/":            {"name": "F"},
		"quick-replies/":      {"shortcut": "/x", "content": "c"},
		"customer-companies/": {"name": "E"},
	} {
		status, _ := e.call(admin, "PUT", "/api/"+path+gone, body)
		e.want(path, status, 404)
	}
	first := e.ok(admin, "POST", "/api/quick-replies", fiber.Map{"shortcut": "/oi", "content": "Olá"})["id"].(string)
	status, _ := e.call(admin, "POST", "/api/quick-replies", fiber.Map{"shortcut": " /OI ", "content": "Outra"})
	e.want("repeated shortcut", status, 409)
	e.ok(admin, "PUT", "/api/quick-replies/"+first, fiber.Map{"shortcut": "/oi", "content": "Olá!"})
	status, _ = e.call(admin, "POST", "/api/customer-companies", fiber.Map{"name": "E", "state": strings.Repeat("Minas Gerais", 20)})
	e.want("long state", status, 400)
	e.ok(admin, "POST", "/api/customer-companies", fiber.Map{"name": "Cem por cento"})
	if got := fmt.Sprint(e.ok(admin, "GET", "/api/customer-companies?search=%25", nil)["companies"]); got != "[]" {
		t.Fatalf("searching for a percent sign: %s", got)
	}
	e.ok(root, "GET", "/api/admin/health", nil)
	e.ok(admin, "GET", "/api/dashboard", nil)
}
