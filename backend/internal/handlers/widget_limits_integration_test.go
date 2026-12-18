package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

type widgetVisitor struct {
	t      *testing.T
	app    *fiber.App
	widget string
}

func newWidgetVisitor(t *testing.T, e *env) widgetVisitor {
	widget := uuid.NewString()
	e.exec(`INSERT INTO widgets (id, company_id, name, is_active) VALUES ($1, $2, 'Site', true)`, widget, e.company)
	app := fiber.New(fiber.Config{BodyLimit: 50 * 1024 * 1024})
	app.Post("/w/:id/message", SendWidgetMessage(e.svc))
	return widgetVisitor{t, app, widget}
}

func (w widgetVisitor) send(body fiber.Map, session string) (int, fiber.Map) {
	raw, _ := json.Marshal(body)
	request := httptest.NewRequest("POST", "/w/"+w.widget+"/message", strings.NewReader(string(raw)))
	request.Header.Set("Content-Type", "application/json")
	if session != "" {
		request.Header.Set("X-Widget-Session", session)
	}
	response, err := w.app.Test(request, -1)
	if err != nil {
		w.t.Fatal(err)
	}
	data, _ := io.ReadAll(response.Body)
	out := fiber.Map{}
	_ = json.Unmarshal(data, &out)
	return response.StatusCode, out
}

func TestSiteChatCannotFloodTheInbox(t *testing.T) {
	e := newEnv(t)
	w := newWidgetVisitor(t, e)
	for i := 0; i < widgetNewConversationsLimit; i++ {
		if status, out := w.send(fiber.Map{"visitor_id": fmt.Sprint("v", i), "message": "oi"}, ""); status != 200 {
			t.Fatalf("visitor %d: %d %v", i, status, out)
		}
	}
	if status, _ := w.send(fiber.Map{"visitor_id": "one-too-many", "message": "oi"}, ""); status != 429 {
		t.Fatalf("a new conversation past the limit: %d", status)
	}
	e.want("conversations", e.text(`SELECT COUNT(*)::text FROM conversations WHERE company_id = $1`, e.company), fmt.Sprint(widgetNewConversationsLimit))

	// A visitor already talking goes on, up to a pace no person reaches.
	status, _ := w.send(fiber.Map{"visitor_id": "v0-again", "message": "oi"}, "")
	e.want("still limited", status, 429)
	e.exec(`UPDATE conversations SET created_at = NOW() - INTERVAL '11 minutes' WHERE company_id = $1`, e.company)
	status, out := w.send(fiber.Map{"visitor_id": "talker", "message": "oi"}, "")
	if status != 200 {
		t.Fatalf("after ten minutes: %d %v", status, out)
	}
	session := fmt.Sprint(out["session_token"])
	for i := 1; i < widgetMessagesPerMinute; i++ {
		if status, out := w.send(fiber.Map{"visitor_id": "talker", "message": "mais"}, session); status != 200 {
			t.Fatalf("message %d: %d %v", i, status, out)
		}
	}
	if status, _ := w.send(fiber.Map{"visitor_id": "talker", "message": "mais"}, session); status != 429 {
		t.Fatalf("message past the pace: %d", status)
	}
}

func TestSiteChatKeepsTextsSane(t *testing.T) {
	e := newEnv(t)
	w := newWidgetVisitor(t, e)
	status, out := w.send(fiber.Map{"visitor_id": "big", "message": strings.Repeat("a", widgetMessageLimit+1)}, "")
	if status != 400 || !strings.Contains(fmt.Sprint(out["error"]), "4000") {
		t.Fatalf("huge message: %d %v", status, out)
	}
	status, out = w.send(fiber.Map{"visitor_id": "ok", "message": strings.Repeat("ã", widgetMessageLimit), "email": "nao-e-email", "page_url": strings.Repeat("u", 10000)}, "")
	if status != 200 {
		t.Fatalf("message at the limit: %d %v", status, out)
	}
	e.want("preview", e.text(`SELECT length(last_message_preview)::text FROM conversations WHERE company_id = $1`, e.company), "50")
	e.want("invalid e-mail kept out", e.text(`SELECT COALESCE(email, '') FROM contacts WHERE company_id = $1`, e.company), "")
	e.want("page address", e.text(`SELECT length(metadata->>'page_url')::text FROM conversations WHERE company_id = $1`, e.company), "2000")
	if strings.Contains(e.text(`SELECT metadata::text FROM conversations WHERE company_id = $1`, e.company), "0.0.0.0") {
		t.Fatal("the visitor's address was stored")
	}
	status, out = w.send(fiber.Map{"visitor_id": "mail", "message": "oi", "email": " Pessoa@Exemplo.com.br "}, "")
	if status != 200 {
		t.Fatalf("valid e-mail: %d %v", status, out)
	}
	e.want("valid e-mail", e.text(`SELECT email FROM contacts WHERE company_id = $1 AND custom_fields->>'visitor_id' = 'mail'`, e.company), "pessoa@exemplo.com.br")
}
