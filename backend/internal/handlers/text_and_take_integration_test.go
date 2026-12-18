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
