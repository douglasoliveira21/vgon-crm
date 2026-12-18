package handlers

import (
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gofiber/fiber/v2"
)

func TestTextsTheDatabaseCannotStore(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	status, out := e.call(admin, "POST", "/api/tags", fiber.Map{"name": strings.Repeat("ã", 300), "color": "#000000"})
	if status != 400 || !strings.Contains(fmt.Sprint(out["error"]), "limite de") {
		t.Fatalf("long tag = %d %v", status, out)
	}
	e.ok(admin, "POST", "/api/tags", fiber.Map{"name": "Cli\x00ente", "color": "#000000"})
	e.want("tag", e.text(`SELECT name FROM tags WHERE company_id = $1`, e.company), "Cliente")
	conv, _ := e.conversation("open")
	if status, out := e.call(admin, "POST", "/api/conversations/"+conv+"/messages/text", fiber.Map{"content": "o\x00i"}); status >= 500 {
		t.Fatalf("message with a null character = %d %v", status, out)
	}
	e.want("message", e.text(`SELECT content FROM messages WHERE conversation_id = $1 AND sender_type = 'user'`, conv), "oi")
}

func TestOnlyOneAttendantTakesAConversation(t *testing.T) {
	e := newEnv(t)
	for round := 0; round < 6; round++ {
		conv, _ := e.conversation("open")
		agents := []string{e.user("agent"), e.user("agent")}
		codes := make([]int, 2)
		var wait sync.WaitGroup
		for i, agent := range agents {
			wait.Add(1)
			go func(i int, agent string) {
				defer wait.Done()
				codes[i], _ = e.call(agent, "POST", "/api/conversations/"+conv+"/assign", fiber.Map{})
			}(i, agent)
		}
		wait.Wait()
		owner := e.text(`SELECT assigned_to FROM conversations WHERE id = $1`, conv)
		won := 0
		for i, code := range codes {
			switch {
			case code == 200 && agents[i] == owner:
				won++
			case code == 409 || code == 403:
			default:
				t.Fatalf("round %d: agent %d got %d, owner %s", round, i, code, owner)
			}
		}
		if won != 1 {
			t.Fatalf("round %d: %v", round, codes)
		}
	}
	// The administrator still passes a conversation to anyone.
	conv, _ := e.conversation("open")
	first, second := e.user("agent"), e.user("agent")
	e.ok(first, "POST", "/api/conversations/"+conv+"/assign", fiber.Map{})
	e.ok(e.user("admin"), "POST", "/api/conversations/"+conv+"/assign", fiber.Map{"user_id": second})
	e.want("reassigned", e.text(`SELECT assigned_to = $2 FROM conversations WHERE id = $1`, conv, second), "true")
}

func TestLongTextsGetAClearMessage(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	long := strings.Repeat("é", 300)
	funnel := e.ok(admin, "POST", "/api/funnels", fiber.Map{"name": "F", "stages": []fiber.Map{{"name": "S"}}})["id"].(string)
	for _, r := range []struct {
		method, path string
		body         fiber.Map
	}{
		{"POST", "/api/tags", fiber.Map{"name": long, "color": "#000000"}},
		{"PUT", "/api/funnels/" + funnel, fiber.Map{"name": long}},
		{"POST", "/api/widgets", fiber.Map{"name": long}},
		{"POST", "/api/privacy/requests", fiber.Map{"request_type": "access", "requester_name": long}},
		{"POST", "/api/teams", fiber.Map{"name": long}},
		{"POST", "/api/quick-replies", fiber.Map{"shortcut": long, "title": long, "content": "x"}},
	} {
		status, out := e.call(admin, r.method, r.path, r.body)
		if status != 400 || !strings.Contains(fmt.Sprint(out["error"]), "limite de") {
			t.Errorf("%s %s = %d %v", r.method, r.path, status, out["error"])
		}
	}
}

func TestForgotPasswordSaysTheSameForEveryone(t *testing.T) {
	e := newEnv(t)
	agent := e.user("agent")
	app := fiber.New()
	app.Post("/forgot", AuthForgotPassword(e.svc))
	answer := func(email string) string {
		request := httptest.NewRequest("POST", "/forgot", strings.NewReader(fmt.Sprintf(`{"email": %q}`, email)))
		request.Header.Set("Content-Type", "application/json")
		response, err := app.Test(request, -1)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		return fmt.Sprint(response.StatusCode, " ", string(body))
	}
	// E-mail sending is not configured in tests, so the registered address fails inside.
	registered, unknown := answer(agent+"@example.test"), answer("ninguem@example.test")
	if registered != unknown || !strings.HasPrefix(registered, "200") {
		t.Fatalf("registered %q, unknown %q", registered, unknown)
	}
}

func TestOnlyAdminExportsContactData(t *testing.T) {
	e := newEnv(t)
	_, contact := e.conversation("open")
	for _, role := range []string{"marketing", "agent", "sales", "supervisor", "finance"} {
		if status, _ := e.call(e.user(role), "GET", "/api/contacts/"+contact+"/export", nil); status != 403 {
			t.Fatalf("%s exported a contact: %d", role, status)
		}
	}
	if status, _ := e.call(e.user("admin"), "GET", "/api/contacts/"+contact+"/export", nil); status != 200 {
		t.Fatalf("admin export: %d", status)
	}
}

func TestSLAReportFollowsWhatEachRoleSees(t *testing.T) {
	e := newEnv(t)
	var cc string
	if err := e.db.QueryRow(`INSERT INTO customer_companies (company_id, name) VALUES ($1, 'Cliente') RETURNING id`, e.company).Scan(&cc); err != nil {
		t.Fatal(err)
	}
	conv, contact := e.conversation("open")
	e.exec(`UPDATE contacts SET customer_company_id = $1, name = 'Fulano' WHERE id = $2`, cc, contact)
	e.exec(`UPDATE conversations SET assigned_to = $1 WHERE id = $2`, e.user("agent"), conv)
	for _, role := range []string{"agent", "sales"} {
		if status, _ := e.call(e.user(role), "GET", "/api/customer-companies/sla-report.csv", nil); status != 403 {
			t.Fatalf("%s got the report: %d", role, status)
		}
	}
	report := func(user string) string {
		_, out := e.call(user, "GET", "/api/customer-companies/sla-report.csv", nil)
		return fmt.Sprint(out["raw"])
	}
	if strings.Contains(report(e.user("supervisor")), "Fulano") {
		t.Fatal("a supervisor saw a conversation outside the supervised teams")
	}
	if !strings.Contains(report(e.user("admin")), "Fulano") {
		t.Fatal("the administrator lost the conversation")
	}
}

func TestListsHaveAMaximumSize(t *testing.T) {
	e := newEnv(t)
	_, out := e.call(e.user("admin"), "GET", "/api/contacts?limit=100000000", nil)
	if fmt.Sprint(out["limit"]) != "500" {
		t.Fatalf("limit = %v", out["limit"])
	}
}
