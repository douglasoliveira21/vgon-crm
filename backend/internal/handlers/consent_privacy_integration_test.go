package handlers

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

func TestContactConsentIsSaved(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	_, contact := e.conversation("open")
	for status, optedOut := range map[string]string{"opted_out": "true", "revoked": "true", "granted": "false", "unknown": "false"} {
		e.ok(admin, "POST", "/api/contacts/"+contact+"/consent", fiber.Map{"status": status, "source": "manual", "reason": "pediu"})
		e.want(status, e.text(`SELECT consent_status || is_opted_out FROM contacts WHERE id = $1`, contact), status+optedOut)
	}
	if status, _ := e.call(admin, "POST", "/api/contacts/"+uuid.NewString()+"/consent", fiber.Map{"status": "granted"}); status != 404 {
		t.Fatalf("missing contact = %d", status)
	}
}

// Queries with a wrong column or type only fail when that screen is used. This
// asks the database to check every query written in one piece.
func TestQueriesAreValid(t *testing.T) {
	e := newEnv(t)
	start := regexp.MustCompile(`(?i)^(SELECT|INSERT INTO|UPDATE|DELETE FROM|WITH)\s`)
	checked := 0
	for _, dir := range []string{"handlers", "services", "middleware"} {
		files, _ := filepath.Glob("internal/" + dir + "/*.go")
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			set := token.NewFileSet()
			tree, err := parser.ParseFile(set, file, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(tree, func(node ast.Node) bool {
				if sum, ok := node.(*ast.BinaryExpr); ok && sum.Op == token.ADD {
					return false // built in parts
				}
				literal, ok := node.(*ast.BasicLit)
				if !ok || literal.Kind != token.STRING {
					return true
				}
				query, _ := strconv.Unquote(literal.Value)
				if query = strings.TrimSpace(query); !start.MatchString(query) || strings.Contains(query, "%s") {
					return true
				}
				statement, err := e.db.Prepare(query)
				if err == nil {
					checked++
					statement.Close()
				} else if message := err.Error(); !strings.Contains(message, "syntax error") && !strings.Contains(message, `relation "call`) {
					t.Errorf("%s: %v", set.Position(literal.Pos()), err)
				}
				return true
			})
		}
	}
	if checked < 500 {
		t.Fatalf("only %d queries checked", checked)
	}
}

func TestBotAnswersAreForgotten(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	flow := uuid.NewString()
	e.exec(`INSERT INTO bot_flows (id, company_id, name, trigger_type, nodes, edges) VALUES ($1, $2, 'F', 'trigger_inbox_message', '[]', '[]')`, flow, e.company)
	answered := func() (string, string) {
		conversation, contact := e.conversation("resolved")
		execution := uuid.NewString()
		e.exec(`INSERT INTO bot_executions (id, flow_id, conversation_id, contact_id, status, context)
			VALUES ($1, $2, $3, $4, 'completed', '{"variables": {"cpf": "123"}, "last_response": "Maria", "current_node_id": "q"}')`, execution, flow, conversation, contact)
		e.exec(`INSERT INTO glpi_flow_states (conversation_id, state) VALUES ($1, '{"full_name": "Maria"}')`, conversation)
		return contact, execution
	}
	left := func(execution string) string {
		return e.text(`SELECT context::text FROM bot_executions WHERE id = $1`, execution)
	}
	old, oldExecution := answered()
	_, recentExecution := answered()
	deleted, deletedExecution := answered()
	e.exec(`UPDATE contacts SET updated_at = NOW() - INTERVAL '900 days' WHERE id = $1`, old)
	e.exec(`UPDATE conversations SET updated_at = NOW() - INTERVAL '900 days' WHERE contact_id = $1`, old)
	e.exec(`INSERT INTO data_retention_policies (id, company_id, resource_type, retention_days, action, is_active) VALUES ($1, $2, 'inactive_contacts', 365, 'anonymize', true)`, uuid.NewString(), e.company)
	if err := runRetentionPolicy(context.Background(), e.db, e.company); err != nil {
		t.Fatal(err)
	}
	e.ok(admin, "DELETE", "/api/contacts/"+deleted, nil)
	e.want("anonymized", left(oldExecution), `{"current_node_id": "q"}`)
	e.want("deleted", left(deletedExecution), `{"current_node_id": "q"}`)
	if !strings.Contains(left(recentExecution), "Maria") {
		t.Fatal("the answers of an active contact were erased")
	}
	e.want("ticket data", e.text(`SELECT COUNT(*) FROM glpi_flow_states s JOIN conversations c ON c.id = s.conversation_id WHERE c.contact_id = $1`, old), "0")
}

func TestInvalidRecordsAreRefused(t *testing.T) {
	e := newEnv(t)
	admin, root := e.user("admin"), e.user("super-admin")
	refused := func(user, path string, body fiber.Map) {
		t.Helper()
		if status, out := e.call(user, "POST", path, body); status != 400 {
			t.Errorf("%s %v = %d %v", path, body, status, out["raw"])
		}
	}
	refused(admin, "/api/campaigns/suppressions", fiber.Map{"channel": "email", "destination": "isto não é e-mail"})
	e.call(admin, "POST", "/api/campaigns/suppressions", fiber.Map{"channel": "email", "destination": " Ana@Empresa.com "})
	e.want("suppression", e.text(`SELECT destination FROM campaign_suppressions WHERE company_id = $1`, e.company), "ana@empresa.com")
	users := "/api/admin/tenants/" + e.company + "/users"
	refused(root, users, fiber.Map{"name": "X", "email": uuid.NewString() + "@e.test", "password": "12345678", "role": "inexistente"})
	if status, out := e.call(root, "POST", users, fiber.Map{"name": "X", "email": uuid.NewString() + "@e.test", "password": "12345678", "role": "supervisor"}); status != 201 {
		t.Fatalf("supervisor = %d %v", status, out["raw"])
	}

	flow := uuid.NewString()
	e.exec(`INSERT INTO bot_flows (id, company_id, name, trigger_type, nodes, edges) VALUES ($1, $2, 'F', 'trigger_inbox_message', '[{"id": "q", "data": {"nodeType": "ask_text", "config": {}}}]', '[]')`, flow, e.company)
	refused(admin, "/api/bot-flows/"+flow+"/publish", nil)
	e.exec(`UPDATE bot_flows SET nodes = '[{"id": "q", "data": {"nodeType": "ask_text", "config": {"question": "Oi?"}}}]' WHERE id = $1`, flow)
	e.ok(admin, "POST", "/api/bot-flows/"+flow+"/publish", nil)
}

func TestPagesDoNotRepeatConversations(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	for i := 0; i < 120; i++ {
		e.conversation("open")
	}
	e.exec(`UPDATE conversations SET last_message_at = '2026-01-01' WHERE company_id = $1`, e.company)
	seen := map[interface{}]bool{}
	for offset := 0; offset < 120; offset += 20 {
		for _, item := range e.ok(admin, "GET", fmt.Sprintf("/api/conversations?limit=20&offset=%d", offset), nil)["conversations"].([]interface{}) {
			seen[item.(map[string]interface{})["id"]] = true
		}
	}
	if len(seen) != 120 {
		t.Fatalf("%d of 120 conversations listed", len(seen))
	}
}

func TestBotLinksOpenButNotTheServerNetwork(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	conversation, _ := e.conversation("open")
	open := func(sender, address string) string {
		e.exec(`DELETE FROM messages WHERE conversation_id = $1`, conversation)
		e.exec(`INSERT INTO messages (id, conversation_id, company_id, sender_type, message_type, media_url, status) VALUES ($1, $2, $3, $4, 'image', $5, 'sent')`, uuid.NewString(), conversation, e.company, sender, address)
		message := e.ok(admin, "GET", "/api/conversations/"+conversation+"/messages", nil)["messages"].([]interface{})[0].(map[string]interface{})
		status, out := e.call("", "GET", message["media_url"].(string), nil)
		return fmt.Sprint(status, out["raw"])
	}
	refused := "Origem da mídia não permitida"
	// .invalid never resolves: getting past the check is enough here.
	if got := open("bot", "https://imagens.invalid/a.png"); strings.Contains(got, refused) {
		t.Fatalf("bot link = %s", got)
	}
	if got := open("contact", "https://imagens.invalid/a.png"); !strings.Contains(got, refused) {
		t.Fatalf("customer link = %s", got)
	}
	for _, address := range []string{"http://127.0.0.1/x", "http://169.254.169.254/latest", "http://localhost:5432/"} {
		if got := open("bot", address); !strings.HasPrefix(got, "502") {
			t.Fatalf("%s = %s", address, got)
		}
	}
}

func TestWrongTwoFactorCodeIsRecorded(t *testing.T) {
	e := newEnv(t)
	user := e.user("agent")
	hash, _ := bcrypt.GenerateFromPassword([]byte("teste-123"), bcrypt.MinCost)
	e.exec(`UPDATE users SET password_hash = $1, two_factor_enabled = true WHERE id = $2`, string(hash), user)
	app := fiber.New()
	app.Post("/login", AuthLogin(e.svc))
	body := fmt.Sprintf(`{"email": %q, "password": "teste-123", "totp_code": "000000"}`, e.text(`SELECT email FROM users WHERE id = $1`, user))
	request := httptest.NewRequest("POST", "/login", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response, err := app.Test(request, -1)
	if err != nil || response.StatusCode != 401 {
		t.Fatalf("login = %v %v", response, err)
	}
	e.want("event", e.text(`SELECT failure_reason FROM login_events WHERE user_id = $1 AND NOT success`, user), "invalid_two_factor_code")
}

func TestCampaignOfSuspendedCompanyWaits(t *testing.T) {
	e := newEnv(t)
	_, contact := e.conversation("open")
	campaign := uuid.NewString()
	e.exec(`INSERT INTO campaigns (id, company_id, name, status, message_content) VALUES ($1, $2, 'C', 'sending', 'oi')`, campaign, e.company)
	e.exec(`INSERT INTO campaign_contacts (id, campaign_id, contact_id, status) VALUES ($1, $2, $3, 'pending')`, uuid.NewString(), campaign, contact)
	e.exec(`UPDATE companies SET is_active = false WHERE id = $1`, e.company)
	if runCampaignSender(context.Background(), e.svc, campaign, e.company, "x") == nil {
		t.Fatal("the campaign job was given as done")
	}
	e.want("campaign", e.text(`SELECT c.status || cc.status FROM campaigns c JOIN campaign_contacts cc ON cc.campaign_id = c.id WHERE c.id = $1`, campaign), "sendingpending")
}

func TestBrokenAddressesAreNotFound(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	for _, path := range []string{"/api/contacts/abc", "/api/conversations/abc", "/api/bot-flows/abc", "/api/deals/abc"} {
		status, out := e.call(admin, "GET", path, nil)
		if status >= 500 || strings.Contains(fmt.Sprint(out), "pq:") {
			t.Errorf("%s = %d %v", path, status, out)
		}
	}
}
