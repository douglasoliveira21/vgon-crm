package handlers

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	ws "github.com/evocrm/backend/internal/websocket"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

func TestSearchShowsOnlyWhatTheRoleMaySee(t *testing.T) {
	e := newEnv(t)
	conv, contact := e.conversation("open")
	e.exec(`UPDATE contacts SET name = 'Fulano Segredo' WHERE id = $1`, contact)
	e.exec(`UPDATE conversations SET last_message_preview = 'cartao final 1234' WHERE id = $1`, conv)
	e.exec(`INSERT INTO customer_companies (id, company_id, name) VALUES ($1, $2, 'Fulano Ltda')`, uuid.NewString(), e.company)
	for role, want := range map[string]string{"marketing": "1 0 0", "finance": "0 0 0", "agent": "1 1 1", "admin": "1 1 1"} {
		out := e.ok(e.user(role), "GET", "/api/search?q=Fulano", nil)
		got := fmt.Sprintf("%d %d %d", len(out["contacts"].([]interface{})), len(out["conversations"].([]interface{})), len(out["companies"].([]interface{})))
		if got != want {
			t.Errorf("%s found contacts/conversations/companies %s, want %s", role, got, want)
		}
	}
}

func TestLiveEventsFollowTheRole(t *testing.T) {
	e := newEnv(t)
	conv, _ := e.conversation("open")
	authorize := LiveEventAuthorizer(e.db)
	event := func(name string) *ws.WSMessage {
		data, _ := json.Marshal(fiber.Map{"conversation_id": conv, "content": "segredo"})
		return &ws.WSMessage{Event: name, Data: data, CompanyID: e.company}
	}
	client := func(role string) *ws.Client {
		return &ws.Client{UserID: e.user(role), CompanyID: e.company, RoleSlug: role}
	}
	for _, role := range []string{"marketing", "finance"} {
		for _, name := range []string{"new_message", "conversation_update", "typing", "message_deleted"} {
			if authorize(client(role), event(name)) {
				t.Errorf("%s received %s", role, name)
			}
		}
		if !authorize(client(role), event("notification")) {
			t.Errorf("%s lost its notifications", role)
		}
	}
	if !authorize(client("admin"), event("new_message")) || !authorize(client("agent"), event("new_message")) {
		t.Fatal("the team stopped receiving messages")
	}
	e.exec(`UPDATE conversations SET assigned_to = $1 WHERE id = $2`, e.user("agent"), conv)
	if authorize(client("agent"), event("new_message")) {
		t.Fatal("an agent received someone else's conversation")
	}
}

func TestBrokenIDsAreNotServerErrors(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	for _, route := range [][2]string{{"POST", "/api/contacts/1/block"}, {"POST", "/api/contacts/1/unlink-glpi"}, {"PUT", "/api/funnels/1"},
		{"DELETE", "/api/tags/1"}, {"POST", "/api/announcements/1/read"}, {"DELETE", "/api/teams/1"}, {"POST", "/api/campaigns/1/pause"}} {
		status, out := e.call(admin, route[0], route[1], fiber.Map{"name": "x"})
		if status != 404 && status != 400 {
			t.Errorf("%s %s = %d %v", route[0], route[1], status, out)
		}
	}
	_, contact := e.conversation("open")
	for _, tag := range []string{uuid.NewString(), ""} {
		status, out := e.call(admin, "POST", "/api/contacts/"+contact+"/tags", fiber.Map{"tag_id": tag})
		if status != 404 && status != 400 {
			t.Errorf("tag %q = %d %v", tag, status, out)
		}
	}
}

func TestFunnelCanBeEdited(t *testing.T) {
	e := newEnv(t)
	admin := e.user("admin")
	funnel := e.ok(admin, "POST", "/api/funnels", fiber.Map{"name": "Vendas", "stages": []fiber.Map{{"name": "Novo"}, {"name": "Proposta"}, {"name": "Vazia"}}})["id"].(string)
	stage := func(name string) string {
		return e.text(`SELECT id FROM funnel_stages WHERE funnel_id = $1 AND name = $2`, funnel, name)
	}
	novo, proposta, vazia := stage("Novo"), stage("Proposta"), stage("Vazia")
	_, contact := e.conversation("open")
	e.ok(admin, "POST", "/api/deals", fiber.Map{"title": "D", "funnel_id": funnel, "stage_id": proposta, "contact_id": contact, "value": 5})
	names := func() string {
		return e.text(`SELECT string_agg(name || CASE WHEN is_won THEN '*' ELSE '' END, ',' ORDER BY position) FROM funnel_stages WHERE funnel_id = $1`, funnel)
	}

	e.ok(admin, "PUT", "/api/funnels/"+funnel, fiber.Map{"name": "Vendas B2B", "stages": []fiber.Map{
		{"id": proposta, "name": "Proposta enviada"}, {"id": novo, "name": "Novo"}, {"name": "Ganho", "is_won": true},
	}})
	e.want("stages", names(), "Proposta enviada,Novo,Ganho*")
	e.want("name", e.text(`SELECT name FROM funnels WHERE id = $1`, funnel), "Vendas B2B")
	e.want("empty stage removed", e.text(`SELECT COUNT(*) FROM funnel_stages WHERE id = $1`, vazia), "0")
	e.want("deal kept", e.text(`SELECT COUNT(*) FROM deals WHERE stage_id = $1`, proposta), "1")

	refused := func(stages []fiber.Map, words string) {
		t.Helper()
		status, out := e.call(admin, "PUT", "/api/funnels/"+funnel, fiber.Map{"name": "Vendas B2B", "stages": stages})
		if status != 400 || !strings.Contains(fmt.Sprint(out["error"]), words) {
			t.Errorf("%v = %d %v", stages, status, out)
		}
	}
	refused([]fiber.Map{{"id": novo, "name": "Novo"}}, "Mova-os")
	refused([]fiber.Map{}, "pelo menos uma")
	refused([]fiber.Map{{"id": proposta, "name": " "}}, "nome")
	other := e.ok(admin, "POST", "/api/funnels", fiber.Map{"name": "Outro", "stages": []fiber.Map{{"name": "X"}}})["id"].(string)
	refused([]fiber.Map{{"id": proposta, "name": "P"}, {"id": e.text(`SELECT id FROM funnel_stages WHERE funnel_id = $1`, other), "name": "X"}}, "não pertence")
	e.want("unchanged", names(), "Proposta enviada,Novo,Ganho*")

	e.ok(admin, "PUT", "/api/funnels/"+funnel, fiber.Map{"name": "Só nome"})
	e.want("stages kept", names(), "Proposta enviada,Novo,Ganho*")
}
