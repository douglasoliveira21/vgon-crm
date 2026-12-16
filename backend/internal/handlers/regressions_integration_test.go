package handlers

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/evocrm/backend/internal/config"
	"github.com/evocrm/backend/internal/database"
	"github.com/evocrm/backend/internal/middleware"
	"github.com/evocrm/backend/internal/services"
	"github.com/evocrm/backend/internal/websocket"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

// env drives the real routes against a disposable database.
type env struct {
	t       *testing.T
	db      *sql.DB
	svc     *services.Container
	app     *fiber.App
	company string
	tokens  map[string]string
}

func newEnv(t *testing.T) *env {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := database.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	wd, _ := os.Getwd()
	if err := os.Chdir("../.."); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })
	if err := database.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	hub := websocket.NewHub()
	go hub.Run()
	cfg := &config.Config{JWTSecret: "test", JWTRefreshSecret: "test-refresh", JWTExpiration: time.Hour, JWTRefreshExpiry: 48 * time.Hour}
	svc := services.NewContainer(db, nil, cfg, hub)
	app := fiber.New()
	SetupRoutes(app, svc, hub)
	e := &env{t: t, db: db, svc: svc, app: app, company: uuid.NewString(), tokens: map[string]string{}}
	e.exec(`INSERT INTO companies (id, name, slug) VALUES ($1, 'Teste', $2)`, e.company, e.company)
	return e
}

func (e *env) exec(query string, args ...interface{}) {
	e.t.Helper()
	if _, err := e.db.Exec(query, args...); err != nil {
		e.t.Fatalf("%s: %v", query, err)
	}
}

func (e *env) text(query string, args ...interface{}) string {
	e.t.Helper()
	var value sql.NullString
	if err := e.db.QueryRow(query, args...).Scan(&value); err != nil {
		e.t.Fatalf("%s: %v", query, err)
	}
	return value.String
}

func (e *env) user(role string) string {
	e.t.Helper()
	id, session := uuid.NewString(), uuid.NewString()
	e.exec(`INSERT INTO users (id, company_id, role_id, name, email, password_hash, is_online, is_super_admin)
		VALUES ($1, $2, (SELECT id FROM roles WHERE slug = $3 ORDER BY is_system DESC LIMIT 1), $4, $5, 'x', true, $6)`,
		id, e.company, role, "Nome "+role, id+"@example.test", role == "super-admin")
	access, refresh, err := middleware.GenerateTokensForSession(id, e.company, role, id+"@example.test", session, e.svc.Config)
	if err != nil {
		e.t.Fatal(err)
	}
	e.exec(`INSERT INTO refresh_tokens (id, user_id, token, expires_at, session_id) VALUES ($1, $2, $3, NOW() + INTERVAL '1 hour', $4)`,
		uuid.NewString(), id, hashAdminToken(refresh), session)
	e.tokens[id] = access
	e.tokens["refresh:"+id] = refresh
	return id
}

// call returns the status and the decoded body; user "" sends no credentials.
func (e *env) call(user, method, path string, body interface{}, headers ...string) (int, map[string]interface{}) {
	e.t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	if user != "" {
		req.Header.Set("Authorization", "Bearer "+e.tokens[user])
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := e.app.Test(req, 10000)
	if err != nil {
		e.t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	out := map[string]interface{}{"raw": string(data)}
	_ = json.Unmarshal(data, &out)
	return resp.StatusCode, out
}

func (e *env) ok(user, method, path string, body interface{}) map[string]interface{} {
	e.t.Helper()
	status, out := e.call(user, method, path, body)
	if status >= 300 {
		e.t.Fatalf("%s %s: %d %v", method, path, status, out["raw"])
	}
	return out
}

func (e *env) conversation(status string) (string, string) {
	contact, conversation := uuid.NewString(), uuid.NewString()
	e.exec(`INSERT INTO contacts (id, company_id, name) VALUES ($1, $2, 'C')`, contact, e.company)
	e.exec(`INSERT INTO conversations (id, company_id, contact_id, status, unread_count) VALUES ($1, $2, $3, $4, 1)`, conversation, e.company, contact, status)
	return conversation, contact
}

func TestWidgetKeepsConversationsPrivate(t *testing.T) {
	e := newEnv(t)
	widget := uuid.NewString()
	e.exec(`INSERT INTO widgets (id, company_id, name, is_active) VALUES ($1, $2, 'Site', true)`, widget, e.company)
	send := func(visitor, token, message string, extra map[string]string) (int, map[string]interface{}) {
		body := map[string]string{"visitor_id": visitor, "name": "Nome " + visitor, "email": "vitima@x.y", "phone": "5511999990000", "message": message}
		for key, value := range extra {
			body[key] = value
		}
		return e.call("", "POST", "/api/widget/"+widget+"/message", body, "X-Widget-Session", token)
	}
	read := func(visitor, token, conversation string) (int, string) {
		status, out := e.call("", "GET", "/api/widget/"+widget+"/messages?visitor_id="+visitor+"&conversation_id="+conversation, nil, "X-Widget-Session", token)
		return status, fmt.Sprint(out["raw"])
	}

	_, victim := send("a", "", "segredo", nil)
	_, stranger := send("b", "", "quero ver", nil)
	if victim["conversation_id"] == nil || stranger["conversation_id"] == nil || victim["conversation_id"] == stranger["conversation_id"] {
		t.Fatalf("conversations: %v / %v", victim["raw"], stranger["raw"])
	}
	if _, raw := read("b", stranger["session_token"].(string), stranger["conversation_id"].(string)); strings.Contains(raw, "segredo") {
		t.Fatal("the stranger read the other visitor's messages")
	}
	if status, _ := read("b", stranger["session_token"].(string), victim["conversation_id"].(string)); status != 401 {
		t.Fatalf("reading another conversation: %d", status)
	}
	if name := e.text(`SELECT c.name FROM contacts c JOIN conversations v ON v.contact_id = c.id WHERE v.id = $1`, victim["conversation_id"]); name != "Nome a" {
		t.Fatalf("victim's contact was renamed to %q", name)
	}
	if notes := e.text(`SELECT COUNT(*) FROM messages WHERE conversation_id = $1 AND is_private`, stranger["conversation_id"]); notes != "1" {
		t.Fatalf("identity notes = %s", notes)
	}

	// The rightful visitor keeps the same conversation, attachments included.
	token := victim["session_token"].(string)
	status, again := send("a", token, "nota.pdf", map[string]string{"media_base64": "data:application/pdf;base64,b2xh", "file_name": "nota.pdf"})
	if status != 200 || again["conversation_id"] != victim["conversation_id"] {
		t.Fatalf("attachment: %d %v", status, again["raw"])
	}
	stored := e.text(`SELECT media_url FROM messages WHERE id = $1 AND message_type = 'document' AND media_filename = 'nota.pdf'`, again["message_id"])
	defer os.Remove("/app" + stored)
	if status, _ := send("a", token, "x", map[string]string{"media_base64": "b2xh", "file_name": "x.html"}); status != 400 {
		t.Fatalf("html attachment accepted: %d", status)
	}
	e.exec(`INSERT INTO messages (id, conversation_id, company_id, sender_type, content, created_at)
		SELECT uuid_generate_v4(), $1, $2, 'bot', 'n' || n, NOW() + n * INTERVAL '1 second' FROM generate_series(1, 120) n`, victim["conversation_id"], e.company)
	if _, raw := read("a", token, victim["conversation_id"].(string)); !strings.Contains(raw, `"n120"`) || strings.Contains(raw, "segredo") {
		t.Fatal("the newest messages were not returned")
	}
}

func TestUserAccessAndHistory(t *testing.T) {
	e := newEnv(t)
	super, target := e.user("super-admin"), e.user("admin")
	conversation, _ := e.conversation("open")
	e.exec(`INSERT INTO messages (id, conversation_id, company_id, sender_type, sender_id, content) VALUES (uuid_generate_v4(), $1, $2, 'user', $3, 'resposta')`, conversation, e.company, target)

	// Renewing uses the role stored now, whatever the old token says.
	e.exec(`UPDATE users SET role_id = (SELECT id FROM roles WHERE slug = 'agent' LIMIT 1) WHERE id = $1`, target)
	renewed, err := e.svc.Auth.RefreshToken(e.tokens["refresh:"+target])
	if err != nil {
		t.Fatal(err)
	}
	e.tokens[target] = renewed.AccessToken
	if status, _ := e.call(target, "GET", "/api/audit-logs", nil); status != 403 {
		t.Fatalf("demoted user still reaches the audit log: %d", status)
	}
	e.exec(`UPDATE users SET role_id = (SELECT id FROM roles WHERE slug = 'admin' LIMIT 1) WHERE id = $1`, target)

	e.ok(super, "PUT", "/api/admin/users/"+target, fiber.Map{"name": "Outro"})
	if status, _ := e.call(target, "GET", "/api/me", nil); status != 200 {
		t.Fatalf("renaming signed the user out: %d", status)
	}
	e.ok(super, "PUT", "/api/admin/users/"+target, fiber.Map{"role": "agent"})
	if status, _ := e.call(target, "GET", "/api/me", nil); status != 401 {
		t.Fatalf("session survived the demotion: %d", status)
	}

	e.ok(super, "DELETE", "/api/admin/users/"+target, nil)
	messages, err := e.svc.Message.GetConversationMessages(conversation, e.company, 10, 0)
	if err != nil || len(messages) != 1 || messages[0].SenderName == nil || *messages[0].SenderName != "Outro" {
		t.Fatalf("history after deleting the user: %+v %v", messages, err)
	}
}

func TestDeletionsAndContacts(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	conversation, contact := e.conversation("open")

	team := e.ok(admin, "POST", "/api/teams", fiber.Map{"name": "Suporte"})["id"].(string)
	e.exec(`UPDATE conversations SET team_id = $1 WHERE id = $2`, team, conversation)
	e.ok(admin, "DELETE", "/api/teams/"+team, nil)
	if left := e.text(`SELECT team_id FROM conversations WHERE id = $1`, conversation); left != "" {
		t.Fatalf("team still linked: %s", left)
	}

	flow := uuid.NewString()
	e.exec(`INSERT INTO bot_flows (id, company_id, name, trigger_type) VALUES ($1, $2, 'F', 'keyword')`, flow, e.company)
	e.exec(`INSERT INTO bot_executions (id, flow_id, conversation_id, contact_id) VALUES (uuid_generate_v4(), $1, $2, $3)`, flow, conversation, contact)
	e.ok(admin, "DELETE", "/api/bot-flows/"+flow, nil)

	// Another company's records are out of reach.
	otherCompany, otherTeam := uuid.NewString(), uuid.NewString()
	e.exec(`INSERT INTO companies (id, name, slug) VALUES ($1, 'Outra', $2)`, otherCompany, otherCompany)
	e.exec(`INSERT INTO teams (id, company_id, name) VALUES ($1, $2, 'T')`, otherTeam, otherCompany)
	if status, _ := e.call(admin, "DELETE", "/api/teams/"+otherTeam, nil); status != 404 {
		t.Fatalf("deleting another company's team: %d", status)
	}

	var ids []string
	for i := 0; i < 3; i++ {
		ids = append(ids, e.ok(admin, "POST", "/api/contacts", fiber.Map{"name": fmt.Sprint("Sem fone ", i)})["id"].(string))
	}
	for _, id := range ids {
		e.ok(admin, "PUT", "/api/contacts/"+id, fiber.Map{"name": "Editado", "phone": ""})
	}
	e.ok(admin, "PUT", "/api/contacts/"+ids[0], fiber.Map{"phone": "5511988887777"})
	e.ok(admin, "PUT", "/api/contacts/"+ids[0], fiber.Map{"notes": "x"})
	if phone := e.text(`SELECT phone FROM contacts WHERE id = $1`, ids[0]); phone == "" {
		t.Fatal("an omitted phone was erased")
	}
	if status, _ := e.call(admin, "PUT", "/api/contacts/"+ids[1], fiber.Map{"phone": "5511988887777"}); status != 409 {
		t.Fatalf("duplicate phone: %d", status)
	}
	e.ok(admin, "POST", "/api/contacts/"+ids[1]+"/merge", fiber.Map{"duplicate_id": ids[2]})
	e.ok(admin, "POST", "/api/contacts/"+ids[0]+"/merge", fiber.Map{"duplicate_id": ids[1]})
}

func TestSalesFunnel(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	funnel := e.ok(admin, "POST", "/api/funnels", fiber.Map{"name": "V", "stages": []fiber.Map{{"name": "A"}, {"name": "B"}, {"name": "G", "is_won": true}, {"name": "P", "is_lost": true}}})["id"].(string)
	stage := func(name string) string {
		return e.text(`SELECT id FROM funnel_stages WHERE funnel_id = $1 AND name = $2`, funnel, name)
	}
	deal := e.ok(admin, "POST", "/api/deals", fiber.Map{"funnel_id": funnel, "stage_id": stage("A"), "title": "T", "value": 150})["id"].(string)
	move := func(name, want string) {
		t.Helper()
		e.ok(admin, "PUT", "/api/deals/"+deal+"/stage", fiber.Map{"stage_id": stage(name)})
		got := e.text(`SELECT status || (won_at IS NOT NULL)::text || (lost_at IS NOT NULL)::text FROM deals WHERE id = $1 AND stage_id = $2`, deal, stage(name))
		if got != want {
			t.Fatalf("moved to %s: %s, want %s", name, got, want)
		}
	}
	move("G", "wontruefalse")
	if won := e.ok(admin, "GET", "/api/metrics", nil)["metrics"].(map[string]interface{})["deals_won_value"]; won != 150.0 {
		t.Fatalf("deals_won_value = %v", won)
	}
	move("P", "lostfalsetrue")
	move("B", "openfalsefalse")
	e.ok(admin, "PUT", "/api/deals/"+deal, fiber.Map{"status": "won"})
	move("A", "wontruefalse")
	e.ok(admin, "PUT", "/api/deals/"+deal, fiber.Map{"status": "lost", "loss_reason": "Preço"})
	e.ok(admin, "PUT", "/api/deals/"+deal, fiber.Map{"title": "T2"})
	if reason := e.text(`SELECT loss_reason FROM deals WHERE id = $1`, deal); reason != "Preço" {
		t.Fatalf("loss_reason = %q", reason)
	}
	e.ok(admin, "POST", "/api/deals", fiber.Map{"funnel_id": funnel, "stage_id": stage("G"), "title": "Direto", "value": 1})
	e.ok(admin, "DELETE", "/api/funnels/"+funnel, nil)
	if left := e.text(`SELECT COUNT(*) FROM deals WHERE company_id = $1`, e.company); left != "0" {
		t.Fatalf("deals left: %s", left)
	}
}

func TestCampaignSchedule(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	campaign := uuid.NewString()
	e.exec(`INSERT INTO campaigns (id, company_id, name, message_content, status, approval_status) VALUES ($1, $2, 'C', 'oi', 'draft', 'draft')`, campaign, e.company)

	later := time.Now().Add(48 * time.Hour)
	for _, at := range []time.Time{time.Now().Add(time.Hour), later} {
		if _, err := e.svc.Jobs.Enqueue(e.company, "campaign.send", campaign, fiber.Map{}, at); err != nil {
			t.Fatal(err)
		}
	}
	if hours := e.text(`SELECT ROUND(EXTRACT(EPOCH FROM available_at - NOW()) / 3600) FROM durable_jobs WHERE idempotency_key = $1`, campaign); hours != "48" {
		t.Fatalf("job runs in %s hours, want 48", hours)
	}

	edit := fiber.Map{"name": "C", "message_content": "oi", "message_type": "text", "scheduled_at": later.Format(time.RFC3339)}
	e.ok(admin, "PUT", "/api/campaigns/"+campaign, edit)
	delete(edit, "scheduled_at")
	e.ok(admin, "PUT", "/api/campaigns/"+campaign, edit)
	if hours := e.text(`SELECT ROUND(EXTRACT(EPOCH FROM scheduled_at - NOW()) / 3600) FROM campaigns WHERE id = $1`, campaign); hours != "48" {
		t.Fatalf("scheduled in %s hours, want 48", hours)
	}
	edit["scheduled_at"] = ""
	e.ok(admin, "PUT", "/api/campaigns/"+campaign, edit)
	if at := e.text(`SELECT scheduled_at::text FROM campaigns WHERE id = $1`, campaign); at != "" {
		t.Fatalf("schedule not removed: %s", at)
	}

	e.exec(`UPDATE campaigns SET status = 'completed' WHERE id = $1`, campaign)
	if status, _ := e.call(admin, "POST", "/api/campaigns/"+campaign+"/pause", nil); status != 400 {
		t.Fatalf("pausing a completed campaign: %d", status)
	}
	e.exec(`UPDATE campaigns SET status = 'sending' WHERE id = $1`, campaign)
	e.ok(admin, "POST", "/api/campaigns/"+campaign+"/pause", nil)
}

func TestTeamsAndVisibility(t *testing.T) {
	e := newEnv(t)
	admin, supervisor, ana, bia, outsider := e.user("admin"), e.user("supervisor"), e.user("agent"), e.user("agent"), e.user("agent")
	team := e.ok(admin, "POST", "/api/teams", fiber.Map{"name": "T"})["id"].(string)
	for index, member := range []string{supervisor, ana, bia} {
		e.exec(`INSERT INTO team_users (id, team_id, user_id, is_supervisor, created_at) VALUES (uuid_generate_v4(), $1, $2, $3, NOW() + $4 * INTERVAL '1 second')`, team, member, member == supervisor, index)
	}
	rule := func(name string) {
		t.Helper()
		e.ok(admin, "PUT", "/api/teams/"+team, fiber.Map{"name": "T", "distribution_rule": name})
	}
	transfer := func() (string, string) {
		t.Helper()
		conversation, _ := e.conversation("open")
		e.ok(admin, "POST", "/api/conversations/"+conversation+"/transfer", fiber.Map{"team_id": team})
		return conversation, e.text(`SELECT assigned_to FROM conversations WHERE id = $1`, conversation)
	}

	if _, got := transfer(); got != "" {
		t.Fatal("a manual team distributed the conversation")
	}
	rule("round-robin")
	conversation, first := transfer()
	_, second := transfer()
	_, third := transfer()
	if first != ana || second != bia || third != ana {
		t.Fatalf("round robin: %s %s %s", first, second, third)
	}
	rule("least-busy")
	if _, got := transfer(); got != bia {
		t.Fatalf("least busy: %s", got)
	}
	rule("first-available")
	e.exec(`UPDATE users SET availability_status = 'busy' WHERE id = $1`, ana)
	if _, got := transfer(); got != bia {
		t.Fatalf("first available: %s", got)
	}
	e.exec(`UPDATE users SET is_online = false WHERE id = $1`, bia)
	if _, got := transfer(); got != "" {
		t.Fatalf("assigned with nobody available: %s", got)
	}
	if status, _ := e.call(admin, "PUT", "/api/teams/"+team, fiber.Map{"name": "T", "distribution_rule": "keyword"}); status != 400 {
		t.Fatalf("unsupported rule: %d", status)
	}

	// Closing keeps it with the team only.
	e.ok(ana, "POST", "/api/conversations/"+conversation+"/close", nil)
	for user, want := range map[string]int{supervisor: 200, ana: 200, admin: 200, outsider: 403} {
		if status, _ := e.call(user, "GET", "/api/conversations/"+conversation, nil); status != want {
			t.Fatalf("closed conversation for %s: %d, want %d", user, status, want)
		}
	}

	// Badges: the outsider sees only the conversation without team.
	e.conversation("open")
	counts := e.ok(outsider, "GET", "/api/conversations/counts", nil)
	if counts["all"] != 1.0 || counts["unassigned"] != 1.0 || counts["mine"] != 0.0 {
		t.Fatalf("outsider counts: %v", counts["raw"])
	}
	if counts := e.ok(admin, "GET", "/api/conversations/counts", nil); counts["all"].(float64) < 6 {
		t.Fatalf("admin counts: %v", counts["raw"])
	}

	e.exec(`INSERT INTO channels (id, company_id, name, type, status, settings) VALUES (uuid_generate_v4(), $1, 'Zap', 'whatsapp', 'connected', '{"interno":"x"}')`, e.company)
	for _, user := range []string{ana, supervisor, e.user("sales"), e.user("marketing")} {
		raw := fmt.Sprint(e.ok(user, "GET", "/api/channels", nil)["raw"])
		if !strings.Contains(raw, "Zap") || strings.Contains(raw, "interno") {
			t.Fatalf("channels: %s", raw)
		}
	}
	if raw := fmt.Sprint(e.ok(admin, "GET", "/api/channels", nil)["raw"]); !strings.Contains(raw, "interno") {
		t.Fatal("managers lost the channel settings")
	}
	if status, _ := e.call(e.user("finance"), "GET", "/api/channels", nil); status != 403 {
		t.Fatalf("finance reading channels: %d", status)
	}
	if status, _ := e.call(ana, "POST", "/api/channels/email", fiber.Map{}); status != 403 {
		t.Fatalf("agent creating channels: %d", status)
	}

	e.ok(admin, "PUT", "/api/settings/company", fiber.Map{"name": "Nova Razão", "document": "00.000.000/0001-00"})
	if got := e.ok(admin, "GET", "/api/settings/company", nil); got["name"] != "Nova Razão" || got["document"] != "00.000.000/0001-00" {
		t.Fatalf("company: %v", got["raw"])
	}
	if status, _ := e.call(ana, "PUT", "/api/settings/company", fiber.Map{"name": "X"}); status != 403 {
		t.Fatalf("agent editing the company: %d", status)
	}
}
