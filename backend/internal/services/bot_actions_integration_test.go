package services

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evocrm/backend/internal/config"
	"github.com/google/uuid"
)

func (f *botFixture) text(query string, args ...interface{}) string {
	f.t.Helper()
	var value *string
	if err := f.db.QueryRow(query, args...).Scan(&value); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	if value == nil {
		return ""
	}
	return *value
}

func (f *botFixture) funnel() (string, string, string) {
	funnel, first, second := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.exec(`INSERT INTO funnels (id, company_id, name) VALUES ($1, $2, 'Vendas')`, funnel, f.company)
	f.exec(`INSERT INTO funnel_stages (id, funnel_id, name, position) VALUES ($1, $3, 'Novo', 0), ($2, $3, 'Proposta', 1)`, first, second, funnel)
	return funnel, first, second
}

func TestKeywordsMatch(t *testing.T) {
	for _, c := range []struct {
		keywords, message string
		want              bool
	}{
		{"boleto,", "bom dia", false},
		{" , ", "bom dia", false},
		{"boleto, preço", "qual o PRECO?", true},
		{"boleto", "quero boletos", true},
		{"oi", "depois eu vejo", false},
		{"oi", "oi, tudo bem?", true},
	} {
		if got := keywordsMatch(c.keywords, c.message); got != c.want {
			t.Errorf("keywordsMatch(%q, %q) = %v", c.keywords, c.message, got)
		}
	}
}

func TestWeekdayMatches(t *testing.T) {
	for _, c := range []struct {
		expected, operator string
		want               bool
	}{
		{"Segunda, Terça", "contains", true},
		{"monday", "equals", true},
		{"Segunda-feira", "equals", true},
		{"Sábado, Domingo", "contains", false},
		{"Sábado, Domingo", "not_contains", true},
	} {
		if got := weekdayMatches(time.Monday, c.expected, c.operator); got != c.want {
			t.Errorf("weekdayMatches(%q, %q) = %v", c.expected, c.operator, got)
		}
	}
}

func TestFlowAnswersVariablesAndSales(t *testing.T) {
	f := newBotFixture(t, "[]", "[]")
	funnel, first, second := f.funnel()
	f.exec(`UPDATE bot_flows SET nodes = $2, edges = $3 WHERE company_id = $1`, f.company, flowJSON([]interface{}{
		flowNode("t", "trigger_inbox_message", nil),
		flowNode("q", "ask_text", map[string]interface{}{"question": "Qual produto?", "save_as": "Produto Desejado"}),
		flowNode("m", "send_text", map[string]interface{}{"message": "{{nome}}/{{produto_desejado}}/{{protocolo}}/{{atendente}}/{{inexistente}}/fim"}),
		flowNode("d", "action_create_deal", map[string]interface{}{"stage_id": first, "title": "Venda de {{produto_desejado}}", "value": "1.500,50"}),
		flowNode("c", "action_change_funnel", map[string]interface{}{"stage_id": second}),
		flowNode("n", "action_send_notification", map[string]interface{}{"message": "{{nome}} quer {{produto_desejado}}"}),
	}), flowJSON([]interface{}{
		flowEdge("e1", "t", "q", ""), flowEdge("e2", "q", "m", ""), flowEdge("e3", "m", "d", ""), flowEdge("e4", "d", "c", ""), flowEdge("e5", "c", "n", ""),
	}))

	f.say("oi")
	f.eventually("question", func() bool { return f.status() == "waiting" })
	f.say("Geladeira")
	f.eventually("flow completed", func() bool { return f.status() == "completed" })

	want := fmt.Sprintf("Cliente/Geladeira/%s/nossa equipe//fim", ConversationProtocol(f.conv))
	if f.botMessages(want) != 1 {
		t.Fatalf("message not found: %q", want)
	}
	if got := f.text(`SELECT title || '|' || value::numeric(10,2) || '|' || stage_id FROM deals WHERE company_id = $1 AND funnel_id = $2`, f.company, funnel); got != "Venda de Geladeira|1500.50|"+second {
		t.Fatalf("deal = %q", got)
	}
	if got := f.text(`SELECT COUNT(*) FROM messages WHERE conversation_id = $1 AND is_private AND content = '🔔 Cliente quer Geladeira'`, f.conv); got != "1" {
		t.Fatalf("notification notes = %s", got)
	}
}

func TestFlowTagAndStageTriggers(t *testing.T) {
	f := newBotFixture(t, flowJSON([]interface{}{
		flowNode("t", "trigger_tag_added", map[string]interface{}{"tag_name": "vip"}),
		flowNode("c", "condition_tag", map[string]interface{}{"value": "VIP"}),
		flowNode("y", "send_text", map[string]interface{}{"message": "BEM VINDO VIP"}),
		flowNode("n", "send_text", map[string]interface{}{"message": "SEM TAG"}),
	}), flowJSON([]interface{}{flowEdge("e1", "t", "c", ""), flowEdge("e2", "c", "y", "ENTÃO"), flowEdge("e3", "c", "n", "SENÃO")}))
	f.exec(`UPDATE bot_flows SET trigger_type = 'trigger_tag_added' WHERE company_id = $1`, f.company)
	_, first, second := f.funnel()
	f.exec(`INSERT INTO bot_flows (id, company_id, name, trigger_type, nodes, edges, is_active) VALUES ($1, $2, 'Etapa', 'trigger_funnel_stage', $3, $4, true)`,
		uuid.NewString(), f.company, flowJSON([]interface{}{
			flowNode("t", "trigger_funnel_stage", map[string]interface{}{"stage_id": second}),
			flowNode("m", "send_text", map[string]interface{}{"message": "PROPOSTA ENVIADA"}),
		}), flowJSON([]interface{}{flowEdge("e1", "t", "m", "")}))

	other, vip := uuid.NewString(), uuid.NewString()
	f.exec(`INSERT INTO tags (id, company_id, name) VALUES ($1, $3, 'frio'), ($2, $3, 'Vip')`, other, vip, f.company)
	f.exec(`INSERT INTO contact_tags (contact_id, tag_id) VALUES ($1, $2)`, f.contact, vip)
	f.engine.TriggerTagAdded(f.company, f.contact, other)
	time.Sleep(500 * time.Millisecond)
	if got := f.status(); got != "" {
		t.Fatalf("another tag started the flow (%s)", got)
	}
	f.engine.TriggerTagAdded(f.company, f.contact, vip)
	f.eventually("tag flow", func() bool { return f.botMessages("BEM VINDO VIP") == 1 && f.status() == "completed" })

	deal := uuid.NewString()
	f.exec(`INSERT INTO deals (id, company_id, funnel_id, stage_id, contact_id, title) SELECT $1, $2, funnel_id, id, $3, 'D' FROM funnel_stages WHERE id = $4`, deal, f.company, f.contact, first)
	if err := MoveDeal(f.db, f.company, deal, second); err != nil {
		t.Fatal(err)
	}
	f.engine.TriggerFunnelStage(f.company, deal)
	f.eventually("stage flow", func() bool { return f.botMessages("PROPOSTA ENVIADA") == 1 })
	if f.botMessages("SEM TAG") != 0 {
		t.Fatal("the tag condition took the wrong branch")
	}
}

const (
	glpiCNPJ  = "11222333000181" // entity 5
	otherCNPJ = "11444777000161" // entity 9
)

// fakeGLPI answers the calls the flow makes and keeps the tickets it opened.
type fakeGLPI struct {
	sync.Mutex
	tickets []string
}

func (g *fakeGLPI) opened() []string {
	g.Lock()
	defer g.Unlock()
	return append([]string(nil), g.tickets...)
}

func (g *fakeGLPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(v interface{}) { json.NewEncoder(w).Encode(v) }
	entity := func(id int, cnpj string) map[string]interface{} {
		return map[string]interface{}{"id": id, "name": "Empresa " + cnpj, "completename": "Empresa " + cnpj}
	}
	switch path := r.URL.Path; {
	case strings.HasPrefix(path, "/message/"): // Evolution, not GLPI
		reply(map[string]interface{}{"key": map[string]string{"id": uuid.NewString()}})
	case path == "/initSession":
		reply(map[string]string{"session_token": "s"})
	case path == "/listSearchOptions/Entity":
		reply(map[string]interface{}{"2": map[string]string{"name": "ID", "field": "id", "table": "glpi_entities"}, "76": map[string]string{"name": "CNPJ", "field": "cnpj"}})
	case path == "/search/Entity":
		rows := []interface{}{}
		switch value := r.URL.Query().Get("criteria[0][value]"); {
		case strings.Contains(value, glpiCNPJ):
			rows = append(rows, map[string]interface{}{"2": 5, "76": glpiCNPJ})
		case strings.Contains(value, otherCNPJ):
			rows = append(rows, map[string]interface{}{"2": 9, "76": otherCNPJ})
		}
		reply(map[string]interface{}{"totalcount": len(rows), "data": rows})
	case path == "/Entity/5":
		reply(entity(5, glpiCNPJ))
	case path == "/Entity/9":
		reply(entity(9, otherCNPJ))
	case path == "/Ticket" && r.Method == http.MethodPost:
		var body struct {
			Input struct {
				Content string `json:"content"`
			} `json:"input"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		g.Lock()
		g.tickets = append(g.tickets, body.Input.Content)
		g.Unlock()
		w.WriteHeader(http.StatusCreated)
		reply(map[string]interface{}{"id": 77})
	case strings.HasPrefix(path, "/Ticket/") && path != "/Ticket/77":
		w.WriteHeader(http.StatusNotFound)
		reply([]string{"ERROR_ITEM_NOT_FOUND"})
	case path == "/Ticket/77":
		reply(map[string]interface{}{"id": 77, "name": "Folha de pagamento", "entities_id": 5, "status": 2})
	default:
		reply(map[string]interface{}{})
	}
}

func glpiFixture(t *testing.T, nodeType string) (*botFixture, *fakeGLPI) {
	f := newBotFixture(t, flowJSON([]interface{}{
		flowNode("t", "trigger_inbox_message", nil), flowNode("g", nodeType, nil),
		flowNode("e", "send_text", map[string]interface{}{"message": "SEGUIU"}),
	}), flowJSON([]interface{}{flowEdge("e1", "t", "g", ""), flowEdge("e2", "g", "e", "")}))
	fake := &fakeGLPI{}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	f.exec(`UPDATE channels SET type = 'whatsapp' WHERE id = $1`, f.channel)
	f.exec(`INSERT INTO whatsapp_instances (id, company_id, channel_id, instance_name, status) VALUES ($1, $2, $3, $4, 'connected')`, uuid.NewString(), f.company, f.channel, f.company)
	f.engine.evo = NewEvolutionService(&config.Config{EvolutionAPIURL: server.URL}, f.db, f.engine.wsHub)
	flow := NewGLPIFlowEngine(f.db, f.engine.wsHub, f.engine.evo, NewGLPIService(server.URL, "app"), "user", f.company)
	flow.descriptionWindow = 400 * time.Millisecond
	flow.SetBotEngine(f.engine)
	f.engine.glpiFlow = flow
	return f, fake
}

// botSaid waits for the n-th message of the bot and returns it.
func (f *botFixture) botSaid(n int) string {
	f.t.Helper()
	count := func() string {
		return f.text(`SELECT COUNT(*) FROM messages WHERE conversation_id = $1 AND sender_type = 'bot' AND NOT COALESCE(is_private, false)`, f.conv)
	}
	f.eventually(fmt.Sprintf("bot message %d", n), func() bool { return count() >= fmt.Sprint(n) && len(count()) >= len(fmt.Sprint(n)) })
	return f.text(`SELECT content FROM messages WHERE conversation_id = $1 AND sender_type = 'bot' AND NOT COALESCE(is_private, false) ORDER BY created_at OFFSET $2 LIMIT 1`, f.conv, n-1)
}

func (f *botFixture) sayOnWhatsApp(message string) {
	f.engine.TriggerBot(f.company, f.conv, f.contact, f.channel, message, f.company, "5511999990000")
}

func (f *botFixture) tellGLPI(message string) {
	f.engine.glpiFlow.HandleGLPIMessage(f.company, f.conv, f.contact, "", "5511999990000", message)
}

func TestGLPIOpensOneTicket(t *testing.T) {
	f, fake := glpiFixture(t, "glpi_open_ticket")
	f.sayOnWhatsApp("oi")
	f.botSaid(1)
	f.tellGLPI(glpiCNPJ)
	f.eventually("entity found", func() bool { return f.botMessages("Empresa "+glpiCNPJ) > 0 })
	step := func() string { return f.engine.glpiFlow.loadState(f.conv).Step }
	for i := 0; i < 3 && strings.Contains(step(), "entity"); i++ {
		f.tellGLPI("1")
	}
	for _, answer := range []string{"Maria da Silva", "maria@example.test", "Impressora"} {
		before := step()
		f.tellGLPI("") // a photo or an audio without text
		if got := step(); got != before {
			t.Fatalf("an empty answer moved %q to %q", before, got)
		}
		f.tellGLPI(answer)
		if step() == before {
			t.Fatalf("%q was not accepted at step %q", answer, before)
		}
	}
	// The customer keeps typing: still one ticket, with everything in it.
	f.tellGLPI("Não imprime")
	f.tellGLPI("<b>urgente</b>")
	f.eventually("ticket", func() bool { return len(fake.opened()) > 0 })
	time.Sleep(700 * time.Millisecond)
	f.eventually("flow goes on after the ticket", func() bool { return f.botMessages("SEGUIU") == 1 })
	tickets := fake.opened()
	if len(tickets) != 1 || !strings.Contains(tickets[0], "Não imprime") || !strings.Contains(tickets[0], "urgente") || strings.Contains(tickets[0], "<b>urgente") {
		t.Fatalf("tickets = %q", tickets)
	}
}

func TestGLPITicketOnlyForItsCompany(t *testing.T) {
	for cnpj, visible := range map[string]bool{glpiCNPJ: true, otherCNPJ: false} {
		// A subtest each, so one fixture's queue stops before the next starts.
		t.Run(cnpj, func(t *testing.T) {
			f, _ := glpiFixture(t, "glpi_check_status")
			f.sayOnWhatsApp("oi")
			f.botSaid(1)
			f.tellGLPI(cnpj)
			f.tellGLPI("77")
			f.eventually("answer", func() bool { return f.botMessages("77") > 0 })
			if got := f.botMessages("Folha de pagamento") > 0; got != visible {
				t.Errorf("ticket visible = %v, want %v", got, visible)
			}
		})
	}
}

func TestGLPIBlockedForOtherCompanies(t *testing.T) {
	f, fake := glpiFixture(t, "glpi_open_ticket")
	f.engine.glpiFlow.cfg.CompanyID = uuid.NewString()
	f.sayOnWhatsApp("oi")
	f.eventually("flow goes on without GLPI", func() bool { return f.botMessages("SEGUIU") == 1 })
	if f.botMessages("CNPJ") != 0 || len(fake.opened()) != 0 {
		t.Fatal("another company reached the helpdesk")
	}
}

// A customer who does not find the ticket must be able to leave the question.
func TestGLPITicketNotFoundGoesBackToMenu(t *testing.T) {
	menuFixture := func(t *testing.T, afterCheck ...interface{}) *botFixture {
		f, _ := glpiFixture(t, "glpi_check_status")
		edges := append([]interface{}{
			flowEdge("e1", "t", "m", ""), flowEdge("e2", "m", "g", "Opção 1"), flowEdge("e3", "m", "s", "Opção 2"),
		}, afterCheck...)
		f.exec(`UPDATE bot_flows SET nodes = $2, edges = $3 WHERE company_id = $1`, f.company, flowJSON([]interface{}{
			flowNode("t", "trigger_inbox_message", nil),
			flowNode("m", "ask_options", map[string]interface{}{"question": "MENU", "options": []string{"Ver chamado", "Suporte"}}),
			flowNode("g", "glpi_check_status", nil),
			flowNode("s", "send_text", map[string]interface{}{"message": "SUPORTE"}),
			flowNode("e", "send_text", map[string]interface{}{"message": "SEGUIU"}),
		}), flowJSON(edges))
		f.exec(`UPDATE contacts SET glpi_cnpj = $2, glpi_entity_id = 5, glpi_entity_name = 'Empresa' WHERE id = $1`, f.contact, glpiCNPJ)
		f.sayOnWhatsApp("oi")
		f.eventually("menu", func() bool { return f.botMessages("MENU") == 1 && f.status() == "waiting" })
		f.sayOnWhatsApp("1")
		f.eventually("ticket question", func() bool { return f.botMessages("responda *menu*") == 1 && f.status() == "external_wait" })
		return f
	}
	backAtMenu := func(f *botFixture) {
		f.t.Helper()
		f.eventually("menu again", func() bool { return f.botMessages("MENU") == 2 && f.status() == "waiting" })
		if f.engine.glpiFlow.HasActiveFlow(f.conv) {
			f.t.Fatal("the ticket question is still open")
		}
		f.sayOnWhatsApp("2")
		f.eventually("another option works", func() bool { return f.botMessages("SUPORTE") == 1 })
		if f.botMessages("SEGUIU") != 0 {
			f.t.Fatal("went on as if the ticket had been found")
		}
	}

	for _, answer := range []string{"menu", "Quero voltar ao menu", "voltar", "0", "não tenho", "sair"} {
		t.Run(answer, func(t *testing.T) {
			f := menuFixture(t, flowEdge("e4", "g", "e", ""))
			f.tellGLPI("9999")
			if f.botMessages("#9999 não encontrado") != 1 {
				t.Fatal("missing ticket was not reported")
			}
			f.tellGLPI(answer)
			backAtMenu(f)
		})
	}
	t.Run("three wrong numbers", func(t *testing.T) {
		f := menuFixture(t)
		for _, answer := range []string{"9999", "abc", "chamado 8888"} {
			f.tellGLPI(answer)
		}
		if f.botMessages("#8888 não encontrado") != 1 {
			t.Fatal("the number inside a sentence was not read")
		}
		backAtMenu(f)
	})
	t.Run("a right number still works", func(t *testing.T) {
		f := menuFixture(t, flowEdge("e4", "g", "e", ""))
		f.tellGLPI("9999")
		f.tellGLPI("77")
		f.eventually("ticket", func() bool { return f.botMessages("Folha de pagamento") == 1 && f.botMessages("SEGUIU") == 1 })
	})
}

// Without a menu in the flow the question still ends.
func TestGLPITicketNotFoundWithoutMenu(t *testing.T) {
	f, _ := glpiFixture(t, "glpi_check_status")
	f.sayOnWhatsApp("oi")
	f.botSaid(1)
	f.eventually("waiting", func() bool { return f.status() == "external_wait" })
	f.tellGLPI(glpiCNPJ)
	for _, answer := range []string{"9999", "8888", "7777"} {
		f.tellGLPI(answer)
	}
	f.eventually("flow goes on", func() bool { return f.botMessages("SEGUIU") == 1 && !f.engine.glpiFlow.HasActiveFlow(f.conv) })
}
