package services

import (
	"testing"
	"time"
)

func menuNode(nodeType string, options ...interface{}) BotNode {
	return BotNode{ID: "menu", Data: map[string]interface{}{
		"nodeType": nodeType,
		"config":   map[string]interface{}{"options": options},
	}}
}

func TestMenuAnswerRouting(t *testing.T) {
	node := menuNode("ask_options", "Suporte", "Comercial", "Gestão Financeira")
	// "Suporte" was deleted and reconnected, so its edge is the newest one.
	labeled := []BotEdge{
		{ID: "edge_100", Label: "Opção 2", Target: "comercial"},
		{ID: "edge_200", Label: "Opção 3", Target: "financeiro"},
		{ID: "edge_300", Label: "Opção 1", Target: "suporte"},
	}
	for answer, want := range map[string]string{
		"1": "suporte", "*2*": "comercial", "*Ana:*\n3": "financeiro",
		"suporte": "suporte", "quero falar com o comercial": "comercial", "gestao": "financeiro",
		"oi": "", "": "", "9": "", "0": "", "suporte ou comercial": "",
	} {
		got, ok := chooseNextNodeIDForResponse(node, labeled, answer)
		if got != want || ok != (want != "") {
			t.Errorf("answer %q -> %q (%v), want %q", answer, got, ok, want)
		}
	}
}

func TestUnlabeledMenuKeepsLegacyOrder(t *testing.T) {
	edges := buildOutgoingEdges([]BotEdge{
		{ID: "edge_200", Source: "menu", Target: "b"},
		{ID: "edge_100", Source: "menu", Target: "a"},
	})["menu"]
	for answer, want := range map[string]string{"1": "a", "2": "b"} {
		if got, ok := chooseNextNodeIDForResponse(menuNode("ask_options"), edges, answer); !ok || got != want {
			t.Errorf("answer %q -> %q (%v), want %q", answer, got, ok, want)
		}
	}
}

func TestSingleOutputAcceptsAnyAnswer(t *testing.T) {
	edges := []BotEdge{{ID: "a", Target: "next"}, {ID: "b", Label: "timeout", Target: "late"}}
	for _, answer := range []string{"João da Silva", "7", ""} {
		if got, ok := chooseNextNodeIDForResponse(menuNode("ask_text"), edges, answer); !ok || got != "next" {
			t.Errorf("answer %q -> %q (%v), want next", answer, got, ok)
		}
	}
}

func TestNodeDelayDuration(t *testing.T) {
	timed := func(nodeType string, config map[string]interface{}) BotNode {
		return BotNode{Data: map[string]interface{}{"nodeType": nodeType, "config": config}}
	}
	if _, ok := nodeDelayDuration(timed("wait_response", map[string]interface{}{"timeout_minutes": 10.0})); ok {
		t.Error("wait_response must wait for the contact, not for the clock")
	}
	for _, test := range []struct {
		node BotNode
		want time.Duration
	}{
		{timed("wait_seconds", map[string]interface{}{"seconds": 3.0}), 3 * time.Second},
		{timed("wait_minutes", map[string]interface{}{}), 5 * time.Minute},
		{timed("wait_hours", map[string]interface{}{"hours": 2.0}), 2 * time.Hour},
	} {
		if got, ok := nodeDelayDuration(test.node); !ok || got != test.want {
			t.Errorf("delay = %v (%v), want %v", got, ok, test.want)
		}
	}
}

func TestFinishedBranchDoesNotJumpToAnother(t *testing.T) {
	nodes := []BotNode{{ID: "a"}, {ID: "b"}, {ID: "loose"}}
	edges := []BotEdge{{Source: "menu", Target: "a"}, {Source: "menu", Target: "b"}}
	if next := findNextNodeByPosition(nodes[0], nodes[:2], edges, map[string]bool{"a": true}); next != nil {
		t.Errorf("branch a continued into %s", next.ID)
	}
	if next := findNextNodeByPosition(nodes[0], nodes, edges, map[string]bool{"a": true}); next == nil || next.ID != "loose" {
		t.Error("unconnected block should still be reached by position")
	}
}
