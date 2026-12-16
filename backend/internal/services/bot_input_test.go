package services

import "testing"

func TestNormalizeBotInput(t *testing.T) {
	for input, want := range map[string]string{
		"1":                                 "1",
		" 1. ":                              "1",
		"*1*":                               "1",
		"1️⃣":                               "1",
		"‎1​":                               "1",
		"*Juliana - (Processos):*\n1":       "1",
		"*Juliana - (Processos):*\r\n\r\n1": "1",
		"*Juliana*:\n2":                     "2",
		"*Juliana*\n2":                      "2",
		"_Juliana_\n\n2":                    "2",
		"Juliana:\n2":                       "2",
		"*Juliana:* 3":                      "3",
		"*Juliana*: 3":                      "3",
		"1\n\n*Juliana*":                    "1",
		"*Equipe 24h*\n12.345.678/0001-90":  "12.345.678/0001-90",
		"*Juliana:*\nquero suporte":         "quero suporte",

		// Not signatures: the text must survive untouched.
		"quero o produto 1":       "quero o produto 1",
		"quero o produto\n1":      "quero o produto\n1",
		"*Urgente*\nsem internet": "*Urgente*\nsem internet",
		"1\n2":                    "1\n2",
		"+5511999998888":          "+5511999998888",
		"glpi_cnpj_found:12":      "glpi_cnpj_found:12",
		"":                        "",
	} {
		if got := normalizeBotInput(input); got != want {
			t.Errorf("normalizeBotInput(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestConditionMatchesSignedMenuAnswer(t *testing.T) {
	engine := &BotEngine{}
	node := BotNode{ID: "c1", Type: "condition", Data: map[string]interface{}{
		"config": map[string]interface{}{"field": "message", "operator": "equals", "value": "1"},
	}}
	for input, want := range map[string]bool{
		"*Juliana - (Processos):*\n1": true,
		"*Juliana - (Processos):*\n2": false,
	} {
		got := engine.evaluateCondition(node, "", "", "", normalizeBotInput(input))
		if got == nil || *got != want {
			t.Errorf("condition for %q = %v, want %v", input, got, want)
		}
	}
}
