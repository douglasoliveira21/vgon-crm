package handlers

import (
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/evocrm/backend/internal/services"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

func TestCampaignNeedsItsAudience(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	chosen := e.contactWithPhone("5511977770001")
	e.contactWithPhone("5511977770002")
	create := func(extra fiber.Map) (int, map[string]interface{}) {
		body := fiber.Map{"name": "C", "message_content": "x", "message_type": "text"}
		for key, value := range extra {
			body[key] = value
		}
		return e.call(admin, "POST", "/api/campaigns", body)
	}
	for _, missing := range []fiber.Map{{"filter_tag": ""}, {"contact_ids": []string{}}} {
		status, _ := create(missing)
		e.want("nobody chosen", status, 400)
	}
	for want, extra := range map[string]fiber.Map{"2": {}, "1": {"contact_ids": []string{chosen}}} {
		status, out := create(extra)
		e.want("create", status, 201)
		e.want("recipients", e.text(`SELECT COUNT(*) FROM campaign_contacts WHERE campaign_id = $1`, out["id"]), want)
	}
}

func TestReactivatedTenantIsNotErased(t *testing.T) {
	e := newEnv(t)
	root := e.user("super-admin")
	add := func(active bool) string {
		id := uuid.NewString()
		e.exec(`INSERT INTO companies (id, name, slug, is_active, deletion_scheduled_at) VALUES ($1, 'Del', $2, $3, NOW() - INTERVAL '1 minute')`, id, id, active)
		return id
	}
	edited, alreadyActive, abandoned, renamed := add(false), add(true), add(false), add(false)
	e.ok(root, "PUT", "/api/admin/tenants/"+edited, fiber.Map{"name": "Del", "is_active": true})
	e.ok(root, "PUT", "/api/admin/tenants/"+renamed, fiber.Map{"name": "Outro", "is_active": false})
	e.want("date cleared", e.text(`SELECT deletion_scheduled_at IS NULL FROM companies WHERE id = $1`, edited), "true")
	if err := PurgeExpiredTenants(e.svc); err != nil {
		t.Fatal(err)
	}
	for id, left := range map[string]string{edited: "1", alreadyActive: "1", abandoned: "0", renamed: "0"} {
		e.want("left", e.text(`SELECT COUNT(*) FROM companies WHERE id = $1`, id), left)
	}
}

func TestMergeLeavesOneOpenConversation(t *testing.T) {
	e := newEnv(t)
	admin, agent := e.user("admin"), e.user("agent")
	channel, _ := e.whatsappChannel()
	keep, gone := e.contactWithPhone("5511966660001"), e.contactWithPhone("5511966660002")
	recent, old := e.conversationOn(channel, keep, "open"), e.conversationOn(channel, gone, "in_progress")
	e.exec(`UPDATE conversations SET last_message_at = NOW(), unread_count = 1 WHERE id = $1`, recent)
	e.exec(`UPDATE conversations SET last_message_at = NOW() - INTERVAL '1 hour', unread_count = 2, assigned_to = $2 WHERE id = $1`, old, agent)
	e.ok(admin, "POST", "/api/contacts/"+keep+"/merge", fiber.Map{"duplicate_id": gone})
	e.want("kept", e.text(`SELECT status || unread_count || (assigned_to = $2) FROM conversations WHERE id = $1`, recent, agent), "in_progress3true")
	e.want("closed", e.text(`SELECT status || (resolved_at IS NULL) FROM conversations WHERE id = $1`, old), "resolvedtrue")
}

func TestConsentHistoryOnlyOnChange(t *testing.T) {
	e := newEnv(t)
	admin, contact := e.user("admin"), e.contactWithPhone("5511966660003")
	for _, step := range []struct{ status, entries string }{{"unknown", "0"}, {"granted", "1"}, {"granted", "1"}, {"revoked", "2"}} {
		e.ok(admin, "PUT", "/api/contacts/"+contact, fiber.Map{"name": "N", "consent_status": step.status, "consent_source": "", "consent_text": ""})
		e.want("entries after "+step.status, e.text(`SELECT COUNT(*) FROM contact_consents WHERE contact_id = $1`, contact), step.entries)
	}
}

func TestTeamTransferReopens(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	channel, _ := e.whatsappChannel()
	contact, team := e.contactWithPhone("5511966660004"), uuid.NewString()
	e.exec(`INSERT INTO teams (id, company_id, name) VALUES ($1, $2, 'T')`, team, e.company)
	old := e.conversationOn(channel, contact, "resolved")
	e.exec(`UPDATE conversations SET assigned_to = $2, resolved_at = NOW() WHERE id = $1`, old, admin)
	e.ok(admin, "POST", "/api/conversations/"+old+"/transfer", fiber.Map{"team_id": team})
	e.want("queue", e.text(`SELECT status || (assigned_to IS NULL) || (resolved_at IS NULL) FROM conversations WHERE id = $1`, old), "opentruetrue")
	e.exec(`UPDATE conversations SET status = 'resolved' WHERE id = $1`, old)
	e.conversationOn(channel, contact, "open")
	status, _ := e.call(admin, "POST", "/api/conversations/"+old+"/transfer", fiber.Map{"team_id": team})
	e.want("beside an open one", status, 409)
}

func TestQuotesNameTheirAuthor(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	channel, _ := e.whatsappChannel()
	contact := e.contactWithPhone("5511966660005")
	conversation := e.conversationOn(channel, contact, "open")
	for sender, author := range map[string]string{"bot": "Assistente", "contact": "C"} {
		quoted := uuid.NewString()
		e.exec(`INSERT INTO messages (id, conversation_id, company_id, sender_type, content, message_type) VALUES ($1, $2, $3, $4, 'menu', 'text')`, quoted, conversation, e.company, sender)
		status, out := e.call(admin, "POST", "/api/conversations/"+conversation+"/messages/text", fiber.Map{"content": "ok", "reply_to_id": quoted})
		e.want("send", status, 201)
		e.want("author", e.text(`SELECT reply_to_sender || reply_to_content FROM messages WHERE id = $1 AND reply_to_id = $2`, out["id"], quoted), author+"menu")
	}
}

func TestMentionOfALongerName(t *testing.T) {
	e := newEnv(t)
	ana, paula, admin := e.user("admin"), e.user("admin"), e.user("admin")
	e.exec(`UPDATE users SET name = 'Ana', email = 'ana@' || id WHERE id = $1`, ana)
	e.exec(`UPDATE users SET name = 'Ana Paula (TI)', email = 'apaula@' || id WHERE id = $1`, paula)
	channel, _ := e.whatsappChannel()
	conversation := e.conversationOn(channel, e.contactWithPhone("5511966660006"), "open")
	note := func(text string) {
		e.exec(`DELETE FROM messages WHERE conversation_id = $1`, conversation)
		e.exec(`INSERT INTO messages (id, conversation_id, company_id, sender_type, sender_id, content, message_type, is_private) VALUES ($1, $2, $3, 'user', $4, $5, 'text', true)`, uuid.NewString(), conversation, e.company, admin, text)
	}
	sees := func(user string) bool {
		_, out := e.call(user, "GET", "/api/conversations?mentions=true", nil)
		return strings.Contains(fmt.Sprint(out), conversation)
	}
	for _, test := range []struct {
		text       string
		ana, paula bool
	}{{"veja @Ana Paula (TI)", false, true}, {"veja @ana, por favor", true, false}, {"@Ana Paula (TI) e @Ana", true, true}, {"nada", false, false}} {
		note(test.text)
		e.want(test.text, fmt.Sprint(sees(ana), sees(paula)), fmt.Sprint(test.ana, test.paula))
	}
}

func TestEmailChannelEditKeepsWhatWasNotTyped(t *testing.T) {
	current := services.EmailChannelSettings{IMAPHost: "imap.x", Username: "a@x", Password: "old", SMTPPassword: "old", Mailbox: "INBOX", LastUID: 9}
	body := emailChannelRequest{IMAPHost: "imap.x", Username: "a@x", Mailbox: "INBOX"}
	edit := func() string {
		got := emailSettingsFromRequest(body, &current)
		return fmt.Sprint(got.Password, " ", got.SMTPPassword, " ", got.LastUID)
	}
	check := func(label, want string) {
		t.Helper()
		if got := edit(); got != want {
			t.Errorf("%s: got %s, want %s", label, got, want)
		}
	}
	check("nothing typed", "old old 9")
	body.Password = "new"
	check("new password", "new new 9")
	current.SMTPPassword = "other"
	check("separate sending password", "new other 9")
	body.Username = "b@x"
	check("another mailbox", "new other 0")
}

func TestMediaInParts(t *testing.T) {
	app := fiber.New()
	mp3 := "ID3" + strings.Repeat("x", 97)
	app.Get("/", func(c *fiber.Ctx) error { return sendMedia(c, []byte(mp3), "audio", "audio/ogg") })
	for requested, want := range map[string]string{
		"": "200 100  audio/mpeg", "bytes=0-1": "206 2 bytes 0-1/100 audio/mpeg",
		"bytes=90-": "206 10 bytes 90-99/100 audio/mpeg", "bytes=-5": "206 5 bytes 95-99/100 audio/mpeg",
		"bytes=0-500": "206 100 bytes 0-99/100 audio/mpeg", "bytes=x": "200 100  audio/mpeg",
	} {
		request := httptest.NewRequest("GET", "/", nil)
		if requested != "" {
			request.Header.Set("Range", requested)
		}
		response, err := app.Test(request)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		if got := fmt.Sprintf("%d %d %s %s", response.StatusCode, len(body), response.Header.Get("Content-Range"), response.Header.Get("Content-Type")); got != want {
			t.Errorf("%q: got %s, want %s", requested, got, want)
		}
	}
	if got := mediaContentType([]byte("<html><script>"), "image", "image/jpeg"); got != "image/jpeg" {
		t.Errorf("a page must never be served as one: %s", got)
	}
}
