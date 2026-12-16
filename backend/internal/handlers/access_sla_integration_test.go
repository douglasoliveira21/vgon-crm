package handlers

import (
	"database/sql"
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// whatsappChannel connects a channel to a fake Evolution API.
func (e *env) whatsappChannel() (string, string) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		fmt.Fprintf(w, `{"key":{"id":"%s"}}`, uuid.NewString())
	}))
	e.t.Cleanup(server.Close)
	e.svc.Config.EvolutionAPIURL = server.URL
	channel, name := uuid.NewString(), "i"+uuid.NewString()
	e.exec(`INSERT INTO channels (id, company_id, name, type, status, is_active) VALUES ($1, $2, 'Z', 'whatsapp', 'connected', true)`, channel, e.company)
	e.exec(`INSERT INTO whatsapp_instances (id, company_id, channel_id, instance_name, status) VALUES ($1, $2, $3, $4, 'connected')`, uuid.NewString(), e.company, channel, name)
	return channel, name
}

func (e *env) want(label string, got, want interface{}) {
	e.t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		e.t.Fatalf("%s: got %v, want %v", label, got, want)
	}
}

func (e *env) start(user, phone string) (int, string) {
	status, out := e.call(user, "POST", "/api/conversations/start", map[string]string{"phone": phone, "message": "oi"})
	return status, fmt.Sprint(out["conversation_id"])
}

func (e *env) open(user, conversation string) int {
	status, _ := e.call(user, "GET", "/api/conversations/"+conversation, nil)
	return status
}

func TestConversationAccessByRole(t *testing.T) {
	e := newEnv(t)
	e.whatsappChannel()
	admin, supervisor, agent, colleague, sales := e.user("admin"), e.user("supervisor"), e.user("agent"), e.user("agent"), e.user("sales")
	team := uuid.NewString()
	e.exec(`INSERT INTO teams (id, company_id, name) VALUES ($1, $2, 'T')`, team, e.company)
	e.exec(`INSERT INTO team_users (id, team_id, user_id, is_supervisor) VALUES ($1, $2, $3, true)`, uuid.NewString(), team, supervisor)

	status, own := e.start(supervisor, "31977776666")
	e.want("supervisor starts", status, 200)
	e.want("supervisor opens what they started", e.open(supervisor, own), 200)
	e.want("preview and first response", e.text(`SELECT last_message_preview || (first_response_at IS NOT NULL)::text FROM conversations WHERE id = $1`, own), "oitrue")
	if list := fmt.Sprint(e.ok(supervisor, "GET", "/api/conversations", nil)["raw"]); !strings.Contains(list, own) {
		t.Fatal("the supervisor's own conversation is not in the list")
	}
	e.ok(supervisor, "POST", "/api/conversations/"+own+"/close", nil)
	e.want("supervisor reopens", e.open(supervisor, own), 200)

	// A colleague's customer cannot be messaged behind their back.
	_, theirs := e.start(agent, "31966665555")
	status, _ = e.start(colleague, "31966665555")
	e.want("colleague starts over it", status, 409)
	e.want("messages", e.text(`SELECT COUNT(*) FROM messages WHERE conversation_id = $1`, theirs), 1)

	// Sales people see their own and the queue, and do not manage teams.
	e.want("sales opens a colleague's", e.open(sales, theirs), 403)
	if raw := fmt.Sprint(e.ok(sales, "GET", "/api/search?q=31966665555", nil)["conversations"]); raw != "[]" {
		t.Fatalf("search shows sales a colleague's conversation: %s", raw)
	}
	_, sold := e.start(sales, "31933332222")
	e.want("sales opens their own", e.open(sales, sold), 200)
	e.ok(sales, "GET", "/api/teams", nil)
	e.ok(sales, "GET", "/api/conversations/counts", nil)
	e.ok(sales, "GET", "/api/dashboard?period=today", nil)
	status, _ = e.call(sales, "POST", "/api/teams", map[string]string{"name": "X"})
	e.want("sales creates a team", status, 403)

	// The message must belong to the conversation whose access was checked.
	message := e.text(`SELECT id FROM messages WHERE conversation_id = $1`, theirs)
	status, _ = e.call(supervisor, "DELETE", "/api/conversations/"+own+"/messages/"+message, nil)
	e.want("supervisor deletes through another conversation", status, 404)
	e.ok(agent, "DELETE", "/api/conversations/"+theirs+"/messages/"+message, nil)

	status, _ = e.start(agent, "abc")
	e.want("invalid phone", status, 400)
	e.want("empty contacts", e.text(`SELECT COUNT(*) FROM contacts WHERE company_id = $1 AND COALESCE(phone, '') = ''`, e.company), 0)

	// Closing twice keeps the date; a resolved one stays resolved when unassigned.
	e.ok(admin, "POST", "/api/conversations/"+theirs+"/close", nil)
	first := e.text(`SELECT resolved_at::text FROM conversations WHERE id = $1`, theirs)
	e.ok(admin, "POST", "/api/conversations/"+theirs+"/close", nil)
	e.ok(admin, "POST", "/api/conversations/"+theirs+"/unassign", nil)
	e.want("resolved state", e.text(`SELECT status || resolved_at::text FROM conversations WHERE id = $1`, theirs), "resolved"+first)
	e.ok(admin, "POST", "/api/conversations/"+theirs+"/assign", map[string]string{"user_id": agent})
	e.want("assigned again", e.text(`SELECT status || (resolved_at IS NULL)::text FROM conversations WHERE id = $1`, theirs), "in_progresstrue")
}

func TestDeactivatedUsers(t *testing.T) {
	e := newEnv(t)
	root, admin, agent := e.user("super-admin"), e.user("admin"), e.user("agent")
	conversation, _ := e.conversation("in_progress")
	e.exec(`UPDATE conversations SET assigned_to = $1 WHERE id = $2`, agent, conversation)

	e.ok(root, "PUT", "/api/admin/users/"+agent, map[string]bool{"is_active": false})
	e.want("released", e.text(`SELECT status || (assigned_to IS NULL)::text FROM conversations WHERE id = $1`, conversation), "opentrue")
	for _, action := range []string{"assign", "transfer"} {
		status, out := e.call(admin, "POST", "/api/conversations/"+conversation+"/"+action, map[string]string{"user_id": agent})
		e.want(action+" to a deactivated user", status, 400)
		if !strings.Contains(fmt.Sprint(out["error"]), "desativado") {
			t.Fatalf("%s: %v", action, out["raw"])
		}
	}

	// Two active users left: the place of the deactivated one can be used, and
	// then they cannot come back.
	e.exec(`UPDATE companies SET max_users = 3 WHERE id = $1`, e.company)
	create := func(password string) int {
		status, _ := e.call(root, "POST", "/api/admin/tenants/"+e.company+"/users", map[string]string{"name": "N", "email": uuid.NewString() + "@x.test", "password": password, "role": "agent"})
		return status
	}
	e.want("short password", create("1234567"), 400)
	e.want("new user", create("12345678"), 201)
	status, _ := e.call(root, "PUT", "/api/admin/users/"+agent, map[string]bool{"is_active": true})
	e.want("reactivated over the limit", status, 400)
}

func TestCustomerCompanySLA(t *testing.T) {
	e := newEnv(t)
	_, instance := e.whatsappChannel()
	admin, agent := e.user("admin"), e.user("agent")
	mine, foreign, stranger := uuid.NewString(), uuid.NewString(), uuid.NewString()
	e.exec(`INSERT INTO customer_companies (id, company_id, name, initial_response_sla_minutes, resolution_sla_minutes) VALUES ($1, $2, '=Ação Ltda', 30, 240)`, mine, e.company)
	e.exec(`INSERT INTO companies (id, name, slug) VALUES ($1, 'Outra', $2)`, stranger, stranger)
	e.exec(`INSERT INTO customer_companies (id, company_id, name) VALUES ($1, $2, 'Segredo')`, foreign, stranger)

	incoming := func(phone string) string {
		e.svc.Evolution.HandleWebhook(instance, map[string]interface{}{"event": "messages.upsert", "data": map[string]interface{}{
			"key": map[string]interface{}{"fromMe": false, "remoteJid": phone + "@s.whatsapp.net", "id": uuid.NewString()}, "message": map[string]interface{}{"conversation": "oi"}}})
		return e.text(`SELECT cv.id FROM conversations cv JOIN contacts c ON c.id = cv.contact_id WHERE c.phone = $1 AND cv.company_id = $2`, phone, e.company)
	}
	due := func(conversation string) string {
		return e.text(`SELECT ROUND(EXTRACT(EPOCH FROM first_response_due_at - created_at) / 60)::text FROM conversations WHERE id = $1`, conversation)
	}
	e.exec(`INSERT INTO contacts (id, company_id, name, phone, customer_company_id) VALUES ($1, $2, 'Cliente', '5531944443333', $3)`, uuid.NewString(), e.company, mine)
	conversation := incoming("5531944443333")
	e.want("deadline of a conversation the customer opened", due(conversation), 30)

	// Linking the contact later reaches the conversation already open.
	later := incoming("5531944442222")
	contact := e.text(`SELECT contact_id FROM conversations WHERE id = $1`, later)
	e.want("no company", due(later), "")
	e.ok(admin, "PUT", "/api/contacts/"+contact, map[string]string{"customer_company_id": mine})
	e.want("linked later", due(later), 30)

	for path, method := range map[string]string{"/api/contacts/" + contact: "PUT", "/api/conversations/" + later + "/customer-company": "PUT", "/api/contacts": "POST"} {
		status, _ := e.call(admin, method, path, map[string]string{"name": "X", "customer_company_id": foreign})
		e.want("another tenant's company on "+path, status, 400)
	}

	// The audio is the first answer.
	e.ok(agent, "POST", "/api/conversations/"+conversation+"/messages/audio", map[string]string{"audio_base64": "data:audio/ogg;base64,T2dnUw=="})
	e.want("first response by audio", e.text(`SELECT (first_response_at IS NOT NULL)::text FROM conversations WHERE id = $1`, conversation), true)

	report := fmt.Sprint(e.ok(admin, "GET", "/api/customer-companies/sla-report.csv", nil)["raw"])
	if !strings.HasPrefix(report, "\uFEFFempresa;cnpj;") {
		t.Fatalf("report does not open in Excel: %q", report[:40])
	}
	reader := csv.NewReader(strings.NewReader(report))
	reader.Comma = ';'
	lines, err := reader.ReadAll()
	if err != nil || len(lines) != 3 {
		t.Fatalf("%v %v", err, lines)
	}
	for _, line := range lines[1:] {
		if line[3] != "(31) 94444-3333" {
			continue
		}
		e.want("company name", line[0], "'=Ação Ltda")
		e.want("first response in time", line[10]+"/"+line[11], "sim/em andamento")
		location, _ := time.LoadLocation("America/Sao_Paulo")
		started, err := time.ParseInLocation("02/01/2006 15:04", line[5], location)
		if err != nil || time.Since(started) > 3*time.Minute || time.Since(started) < -time.Minute {
			t.Fatalf("start time %q is not the local time", line[5])
		}
		return
	}
	t.Fatalf("conversation missing from the report: %v", lines)
}

func TestContactsByPhone(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	create := func(name, phone string) (int, string) {
		status, out := e.call(admin, "POST", "/api/contacts", map[string]string{"name": name, "phone": phone})
		return status, fmt.Sprint(out["id"])
	}
	_, first := create("Ana", "(31) 97777-6666")
	_, second := create("Bia", "31911112222")
	for _, phone := range []string{"553177776666", "5531977776666"} {
		status, _ := e.call(admin, "PUT", "/api/contacts/"+second, map[string]string{"phone": phone})
		e.want("taking the number "+phone, status, 409)
	}
	status, _ := create("X", "12")
	e.want("invalid phone", status, 400)

	e.exec(`INSERT INTO conversations (id, company_id, contact_id, status, last_message_at) VALUES ($1, $2, $3, 'open', NOW())`, uuid.NewString(), e.company, first)
	for _, term := range []string{"(31) 97777-6666", "+55 31 97777-6666", "31 7777-6666", "97777-6666", "Ana"} {
		escaped := url.QueryEscape(term)
		e.want("contacts by "+term, e.ok(admin, "GET", "/api/contacts?search="+escaped, nil)["total"], 1)
		for _, path := range []string{"/api/conversations?search=", "/api/search?q="} {
			if raw := fmt.Sprint(e.ok(admin, "GET", path+escaped, nil)["raw"]); !strings.Contains(raw, "5531977776666") {
				t.Fatalf("%s%s finds nothing: %s", path, term, raw)
			}
		}
	}
	e.want("wildcard", e.ok(admin, "GET", "/api/contacts?search=%25", nil)["total"], 0)

	// Numbers stored before this check, with and without the ninth digit.
	e.exec(`INSERT INTO contacts (id, company_id, name, phone) VALUES ($1, $2, 'Ana antiga', '553177776666')`, uuid.NewString(), e.company)
	duplicates := e.ok(admin, "GET", "/api/contacts/duplicates", nil)["duplicates"].([]interface{})
	e.want("duplicates", len(duplicates), 2)

	// A blocked number is blocked however it was typed.
	e.ok(admin, "POST", "/api/campaigns/suppressions", map[string]string{"channel": "whatsapp", "destination": "(31) 7777-6666"})
	campaign := uuid.NewString()
	e.exec(`INSERT INTO campaigns (id, company_id, name, status) VALUES ($1, $2, 'C', 'draft')`, campaign, e.company)
	tx, err := e.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if total, err := createCampaignRecipients(tx, campaign, e.company, "", nil); err != nil || total != 1 {
		t.Fatalf("recipients: %d %v, want only the contact not blocked", total, err)
	}
}

func TestTagsAndDeals(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	for _, step := range []struct {
		name string
		want int
	}{{" ", 400}, {"VIP", 201}, {" vip ", 409}} {
		status, _ := e.call(admin, "POST", "/api/tags", map[string]string{"name": step.name})
		e.want("tag "+step.name, status, step.want)
	}

	funnel := func() (string, string) {
		id := fmt.Sprint(e.ok(admin, "POST", "/api/funnels", map[string]interface{}{"name": "F", "stages": []map[string]string{{"name": "A"}}})["id"])
		return id, e.text(`SELECT id FROM funnel_stages WHERE funnel_id = $1`, id)
	}
	one, stage := funnel()
	_, otherStage := funnel()
	status, _ := e.call(admin, "POST", "/api/deals", map[string]string{"title": "T", "funnel_id": one, "stage_id": otherStage})
	e.want("deal in another funnel's stage", status, 400)
	deal := fmt.Sprint(e.ok(admin, "POST", "/api/deals", map[string]string{"title": "T", "funnel_id": one, "stage_id": stage})["id"])
	status, _ = e.call(admin, "PUT", "/api/deals/"+deal+"/stage", map[string]string{"stage_id": otherStage})
	e.want("moved to another funnel's stage", status, 400)
	e.ok(admin, "PUT", "/api/deals/"+deal+"/stage", map[string]string{"stage_id": stage})
	e.ok(admin, "PUT", "/api/deals/"+deal, map[string]interface{}{"title": "Novo", "value": 12.5})
	e.want("edited", e.text(`SELECT title || value::float || status FROM deals WHERE id = $1`, deal), "Novo12.5open")
	status, _ = e.call(admin, "PUT", "/api/deals/"+uuid.NewString(), map[string]string{"title": "Z"})
	e.want("missing deal", status, 404)
}

func TestUnsubscribeNeedsTheButton(t *testing.T) {
	e := newEnv(t)
	contact := uuid.NewString()
	e.exec(`INSERT INTO contacts (id, company_id, name, email) VALUES ($1, $2, 'C', 'c@x.test')`, contact, e.company)
	path := "/api/marketing/unsubscribe?token=" + createUnsubscribeToken(e.company, contact, "email", e.svc.Config.JWTSecret, time.Now().Add(time.Hour))
	blocked := func() bool {
		var found bool
		if err := e.db.QueryRow(`SELECT true FROM campaign_suppressions WHERE company_id = $1`, e.company).Scan(&found); err != nil && err != sql.ErrNoRows {
			t.Fatal(err)
		}
		return found
	}
	if page := fmt.Sprint(e.ok("", "GET", path, nil)["raw"]); !strings.Contains(page, `<form method="post">`) || blocked() {
		t.Fatalf("opening the link must only ask: %s", page)
	}
	e.ok("", "POST", path, nil)
	if !blocked() {
		t.Fatal("the button did not unsubscribe")
	}
}
