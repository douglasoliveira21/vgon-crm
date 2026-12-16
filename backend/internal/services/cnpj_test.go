package services

import "testing"

func TestCNPJFromMessage(t *testing.T) {
	for message, want := range map[string]string{
		"11.222.333/0001-81":        "11222333000181",
		"meu cnpj é 11222333000181": "11222333000181",
		"12.abc.345/01de-35":        "12ABC34501DE35",
		"é 12ABC34501DE35":          "12ABC34501DE35",
		"12 ABC 345 01DE 35":        "12ABC34501DE35",
		"12ABC34501DE36":            "",
		"bom dia":                   "",
		"":                          "",
	} {
		if got := cnpjFromMessage(message); got != want {
			t.Errorf("cnpjFromMessage(%q) = %q, want %q", message, got, want)
		}
	}
	if got := FormatCNPJ("12abc34501de35"); got != "12.ABC.345/01DE-35" {
		t.Errorf("FormatCNPJ = %q", got)
	}
}
