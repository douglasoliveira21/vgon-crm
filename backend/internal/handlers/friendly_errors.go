package handlers

import (
	"bytes"
	"encoding/json"
	"log"
	"strings"

	"github.com/evocrm/backend/internal/services"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

var errorTexts = map[string]string{
	"Invalid request":                "Dados inválidos. Confira e tente novamente.",
	"Invalid request body":           "Dados inválidos. Confira e tente novamente.",
	"Invalid payload":                "Dados inválidos. Confira e tente novamente.",
	"Invalid role":                   "Cargo inválido",
	"Invalid ticket ID":              "Número do chamado inválido",
	"Invalid entity ID":              "Entidade do GLPI inválida",
	"Instance name is required":      "Informe o nome da conexão",
	"Instance not found":             "Conexão de WhatsApp não encontrada",
	"Widget not found":               "Widget não encontrado",
	"User not found":                 "Usuário não encontrado",
	"Tenant not found":               "Empresa não encontrada",
	"Conversation not found":         "Conversa não encontrada",
	"Contact not found":              "Contato não encontrado",
	"Media not found":                "Arquivo não encontrado",
	"Media unavailable":              "Arquivo indisponível no momento",
	"Unauthorized":                   "Acesso não autorizado",
	"No fields to update":            "Nada para atualizar",
	"Title and content are required": "Informe o título e o conteúdo",
	"Super admin users cannot be deleted from tenant management": "Super administradores não podem ser removidos por aqui",
}

const internalErrorText = "Erro interno. Tente novamente em instantes."

// friendlyError turns what a person would read on an error into Portuguese
// and keeps database details (table and column names) on the server log.
func friendlyError(status int, text string) (int, string) {
	switch {
	case strings.Contains(text, "invalid input syntax for type uuid"):
		// An address with a broken id points at nothing.
		return fiber.StatusNotFound, "Registro não encontrado"
	case strings.Contains(text, "value too long for type character varying"):
		limit := ""
		if open := strings.LastIndex(text, "("); open >= 0 {
			limit = strings.TrimSuffix(text[open+1:], ")")
		}
		return fiber.StatusBadRequest, "Um dos textos passou do limite de " + limit + " caracteres. Diminua e tente de novo."
	case strings.Contains(text, "invalid byte sequence for encoding"):
		return fiber.StatusBadRequest, "O texto tem um caractere inválido. Digite-o de novo em vez de colar."
	case status >= 500 && (strings.Contains(text, "pq: ") || strings.Contains(text, "sql: ")):
		return status, internalErrorText
	case status >= 500 && strings.Contains(text, "Evolution API"):
		return fiber.StatusBadGateway, whatsappUnreachable
	}
	if translated, ok := errorTexts[text]; ok {
		return status, translated
	}
	if strings.HasPrefix(text, "Failed to ") {
		return status, "Não foi possível concluir a operação. Tente novamente."
	}
	if strings.HasSuffix(text, " not found") {
		return status, "Registro não encontrado"
	}
	return status, text
}

// brokenID tells whether the address carries an id that cannot exist. GLPI
// tickets and entities are numbers, not ids of this system.
func brokenID(c *fiber.Ctx) bool {
	if strings.HasPrefix(c.Path(), "/api/glpi/") {
		return false
	}
	for _, param := range c.Route().Params {
		switch param {
		case "id", "userId", "msgId", "tagId":
			if _, err := uuid.Parse(c.Params(param)); err != nil {
				return true
			}
		}
	}
	return false
}

// CleanRequestText takes the null character out of texts sent to the API.
// It cannot be stored, and refusing the whole form for an invisible
// character pasted from elsewhere helps nobody.
func CleanRequestText() fiber.Handler {
	return func(c *fiber.Ctx) error {
		body := c.Body()
		if bytes.Contains(body, []byte(`\u0000`)) && strings.HasPrefix(string(c.Request().Header.ContentType()), fiber.MIMEApplicationJSON) {
			var payload interface{}
			if json.Unmarshal(body, &payload) == nil {
				if cleaned, err := json.Marshal(services.CleanTextValues(payload)); err == nil {
					c.Request().SetBody(cleaned)
				}
			}
		}
		return c.Next()
	}
}

func FriendlyErrors() fiber.Handler {
	return func(c *fiber.Ctx) error {
		if err := c.Next(); err != nil {
			return err
		}
		response := c.Response()
		status := response.StatusCode()
		if status >= 500 && brokenID(c) {
			log.Printf("[HTTP] %s %s %d with an invalid id", c.Method(), c.Path(), status)
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Registro não encontrado"})
		}
		body := response.Body()
		if status < 400 || len(body) > 64*1024 || !strings.HasPrefix(string(response.Header.ContentType()), fiber.MIMEApplicationJSON) {
			return nil
		}
		var payload map[string]interface{}
		if json.Unmarshal(body, &payload) != nil {
			return nil
		}
		text, ok := payload["error"].(string)
		if !ok {
			return nil
		}
		newStatus, newText := friendlyError(status, text)
		if newStatus == status && newText == text {
			return nil
		}
		if newText == internalErrorText || newStatus != status {
			log.Printf("[HTTP] %s %s %d: %s", c.Method(), c.Path(), status, text)
		}
		payload["error"] = newText
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil
		}
		response.SetStatusCode(newStatus)
		response.SetBodyRaw(raw)
		return nil
	}
}

const whatsappUnreachable = "Não foi possível consultar a conexão do WhatsApp agora. Tente novamente em instantes."

// storageError answers a failed save: a text over the column limit is the
// person's to fix, so it gets a clear 400 instead of a generic failure.
func storageError(c *fiber.Ctx, err error, fallback string) error {
	if status, text := friendlyError(fiber.StatusInternalServerError, err.Error()); status == fiber.StatusBadRequest {
		return c.Status(status).JSON(fiber.Map{"error": text})
	}
	return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": fallback})
}
