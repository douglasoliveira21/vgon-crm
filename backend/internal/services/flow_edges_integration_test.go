package services

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evocrm/backend/internal/config"
	"github.com/google/uuid"
)

func TestConditionValues(t *testing.T) {
	for _, c := range []struct {
		actual, expected, operator string
		want                       bool
	}{
		{"nao quero", "Não", "contains", true},
		{"NÃO", "nao", "equals", true},
		{"qualquer coisa", "", "contains", false},
		{"qualquer coisa", "", "not_contains", true},
		{"qualquer coisa", "", "greater_than", false},
		{"", "", "equals", true},
		{"x", "", "is_not_empty", true},
	} {
		if got := compareCondition(c.actual, c.expected, c.operator); got != c.want {
			t.Errorf("%q %s %q = %v", c.actual, c.operator, c.expected, got)
		}
	}
	for _, c := range []struct {
		hour               int
		expected, operator string
		want               bool
	}{
		{8, "8", "equals", true}, {8, "08", "equals", true}, {8, "08:00", "equals", true}, {8, "8h", "equals", true},
		{18, "8", "contains", false}, {8, "8", "contains", true}, {9, "18", "less_than", true}, {8, "8", "not_contains", false},
	} {
		actual, expected, operator := hourCondition(c.hour, c.expected, c.operator)
		if got := compareCondition(actual, expected, operator); got != c.want {
			t.Errorf("hour %d %s %q = %v", c.hour, c.operator, c.expected, got)
		}
	}
}

func TestBlankOptionsKeepTheirOutputs(t *testing.T) {
	menu := func(options ...interface{}) BotNode {
		return BotNode{Data: map[string]interface{}{"nodeType": "ask_options", "config": map[string]interface{}{"options": options}}}
	}
	edges := func(labels ...string) (list []BotEdge) {
		for _, label := range labels {
			list = append(list, BotEdge{Target: "to " + label, Label: "Opção " + label})
		}
		return
	}
	for _, c := range []struct {
		name   string
		node   BotNode
		edges  []BotEdge
		answer string
		want   string
	}{
		{"third shown as 2", menu("Vendas", "", "Suporte"), edges("1", "3"), "2", "to 3"},
		{"leftover output of the blank", menu("Vendas", "", "Suporte"), edges("1", "2", "3"), "2", "to 3"},
		{"numbered without the blank", menu("Vendas", "", "Suporte"), edges("1", "2"), "2", "to 2"},
		{"by text", menu("Vendas", "", "Suporte"), edges("1", "3"), "suporte", "to 3"},
		{"not connected", menu("", "B", "C"), edges("2", "9"), "2", ""},
		{"no blanks", menu("A", "B", "C"), edges("1", "2", "3"), "3", "to 3"},
		{"trailing blank", menu("A", "B", ""), edges("1", "2"), "2", "to 2"},
	} {
		if got, _ := chooseNextNodeIDForResponse(c.node, c.edges, c.answer); got != c.want {
			t.Errorf("%s: %q", c.name, got)
		}
	}
}

func TestFlowProblem(t *testing.T) {
	ask := flowNode("q", "ask_text", map[string]interface{}{"save_as": "nome"})
	text := flowNode("s", "send_text", map[string]interface{}{"message": "Qual seu nome?"})
	trigger := flowNode("t", "trigger_inbox_message", nil)
	problem := func(nodes, edges []interface{}) bool {
		return FlowProblem([]byte(flowJSON(nodes)), []byte(flowJSON(edges))) != ""
	}
	if !problem([]interface{}{trigger, ask}, []interface{}{flowEdge("1", "t", "q", "")}) {
		t.Error("a silent question was accepted")
	}
	if problem([]interface{}{trigger, text, ask}, []interface{}{flowEdge("1", "t", "s", ""), flowEdge("2", "s", "q", "")}) {
		t.Error("the question asked by the block before was refused")
	}
	if problem([]interface{}{trigger, flowNode("q", "ask_text", map[string]interface{}{"question": "Oi?"})}, []interface{}{}) {
		t.Error("a good question was refused")
	}
}

func TestEditedFlowDoesNotSwallowTheMessage(t *testing.T) {
	nodes, edges := optionsFlow("trigger_inbox_message", "ANTIGO")
	f := newBotFixture(t, nodes, edges)
	f.say("oi")
	f.eventually("old menu", func() bool { return f.status() == "waiting" })
	f.exec(`UPDATE bot_flows SET nodes = $1, edges = $2 WHERE company_id = $3`, flowJSON([]interface{}{
		flowNode("t", "trigger_inbox_message", nil), flowNode("m2", "ask_options", map[string]interface{}{"question": "NOVO", "options": []string{"A", "B"}}),
	}), flowJSON([]interface{}{flowEdge("1", "t", "m2", "")}), f.company)
	f.say("1")
	f.eventually("new menu", func() bool { return f.botMessages("NOVO") == 1 && f.status() == "waiting" })
	if f.botMessages("foi alterado") != 1 {
		t.Fatal("the team was not told")
	}
}

func TestSuspendedCompanyStandsStill(t *testing.T) {
	nodes, edges := optionsFlow("trigger_inbox_message", "MENU")
	f := newBotFixture(t, nodes, edges)
	f.exec(`UPDATE companies SET is_active = false WHERE id = $1`, f.company)
	f.say("oi")
	job := uuid.NewString()
	f.exec(`INSERT INTO durable_jobs (id, company_id, job_type, idempotency_key, payload, available_at) VALUES ($1::uuid, $2, 'bot.flow.execute', $1::text, '{}', NOW() - INTERVAL '1 minute')`, job, f.company)
	time.Sleep(2500 * time.Millisecond)
	if f.botMessages("MENU") != 0 || f.status() != "" {
		t.Fatal("the bot of a suspended company answered")
	}
	if got := f.text(`SELECT status || attempts FROM durable_jobs WHERE id = $1`, job); got != "pending0" {
		t.Fatalf("job of a suspended company = %s", got)
	}
	f.exec(`DELETE FROM durable_jobs WHERE id = $1`, job)
	f.exec(`UPDATE companies SET is_active = true WHERE id = $1`, f.company)
	f.say("oi")
	f.eventually("menu after returning", func() bool { return f.status() == "waiting" })
}

func TestLastAnswerAndClosingDate(t *testing.T) {
	f := newBotFixture(t, flowJSON([]interface{}{
		flowNode("t", "trigger_inbox_message", nil), flowNode("q", "ask_text", map[string]interface{}{"question": "NOTA?", "save_as": "nota"}),
	}), flowJSON([]interface{}{flowEdge("1", "t", "q", "")}))
	f.say("oi")
	f.eventually("question", func() bool { return f.status() == "waiting" })
	f.say("10")
	if got := f.text(`SELECT status || (context -> 'variables' ->> 'nota') FROM bot_executions WHERE conversation_id = $1`, f.conv); got != "completed10" {
		t.Fatalf("last answer = %q", got)
	}

	hours := func() string {
		return f.text(`SELECT ROUND(EXTRACT(EPOCH FROM NOW() - resolved_at) / 3600) FROM conversations WHERE id = $1`, f.conv)
	}
	f.exec(`UPDATE conversations SET status = 'resolved', resolved_at = NOW() - INTERVAL '5 hours' WHERE id = $1`, f.conv)
	closing := BotNode{Data: map[string]interface{}{"close_conversation": true}}
	if err := f.engine.nodeEnd(closing, f.company, f.conv); err != nil || hours() != "5" {
		t.Fatalf("closing date moved: %v, %s hours ago", err, hours())
	}
	f.exec(`UPDATE conversations SET status = 'open' WHERE id = $1`, f.conv)
	if err := f.engine.nodeEnd(closing, f.company, f.conv); err != nil || hours() != "0" {
		t.Fatalf("a reopened conversation kept the old date: %v, %s hours ago", err, hours())
	}
}

func TestDisconnectCompany(t *testing.T) {
	nodes, edges := optionsFlow("trigger_inbox_message", "MENU")
	f := newBotFixture(t, nodes, edges)
	f.exec(`INSERT INTO whatsapp_instances (id, company_id, channel_id, instance_name, status) VALUES ($1, $2, $3, $4, 'connected')`, uuid.NewString(), f.company, f.channel, "n-"+f.company)
	var removed []string
	answer := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		removed = append(removed, r.Method+" "+r.URL.Path)
		w.WriteHeader(answer)
	}))
	defer server.Close()
	evo := NewEvolutionService(&config.Config{EvolutionAPIURL: server.URL}, f.db, f.engine.wsHub)
	if err := evo.DisconnectCompany(f.company); err != nil || strings.Join(removed, ",") != "DELETE /instance/delete/n-"+f.company {
		t.Fatalf("%v %v", err, removed)
	}
	answer = http.StatusInternalServerError
	if evo.DisconnectCompany(f.company) == nil {
		t.Fatal("a failure was hidden")
	}
}
