package handlers

import (
	"log"
	"strings"

	"github.com/evocrm/backend/internal/services"
	"github.com/gofiber/fiber/v2"
)

// GetCompanySettings returns the registration data of the user's own company.
func GetCompanySettings(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		var name, document string
		if err := svc.DB.QueryRow(`SELECT name, COALESCE(document, '') FROM companies WHERE id = $1`, companyID).Scan(&name, &document); err != nil {
			log.Printf("[SETTINGS] failed to load company %s: %v", companyID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível carregar os dados da empresa"})
		}
		return c.JSON(fiber.Map{"name": name, "document": document})
	}
}

func UpdateCompanySettings(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		var body struct {
			Name     string `json:"name"`
			Document string `json:"document"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Dados inválidos"})
		}
		body.Name = strings.TrimSpace(body.Name)
		body.Document = strings.TrimSpace(body.Document)
		if body.Name == "" || len([]rune(body.Name)) > 255 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe um nome com até 255 caracteres"})
		}
		if len([]rune(body.Document)) > 20 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "CNPJ inválido"})
		}
		if _, err := svc.DB.Exec(`
			UPDATE companies SET name = $1, document = NULLIF($2, ''), updated_at = NOW() WHERE id = $3
		`, body.Name, body.Document, companyID); err != nil {
			log.Printf("[SETTINGS] failed to update company %s: %v", companyID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível salvar os dados da empresa"})
		}
		logAuditEvent(svc.DB, c, "company.update", "company", companyID, nil)
		return c.JSON(fiber.Map{"message": "Dados da empresa salvos"})
	}
}
