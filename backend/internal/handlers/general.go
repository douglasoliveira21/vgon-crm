package handlers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/evocrm/backend/internal/middleware"
	"github.com/evocrm/backend/internal/safe"
	"github.com/evocrm/backend/internal/services"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

const campaignMessageDelay = 2 * time.Minute

// campaignReconnectDelay is how often a campaign checks whether WhatsApp is back.
var campaignReconnectDelay = 30 * time.Second

// ============================================
// TEAMS
// ============================================

func GetTeams(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)
		roleSlug, _ := c.Locals("role_slug").(string)
		membershipJoin := ""
		conversationVisibility := ""
		args := []interface{}{companyID}
		if roleSlug == "agent" {
			membershipJoin = " AND EXISTS (SELECT 1 FROM team_users visible_tu WHERE visible_tu.team_id = t.id AND visible_tu.user_id = $2)"
			conversationVisibility = " AND (c.assigned_to = $2 OR c.assigned_to IS NULL)"
			args = append(args, userID)
		} else if roleSlug == "sales" {
			conversationVisibility = " AND " + middleware.ConversationVisibilitySQL(roleSlug, "c", 2)
			args = append(args, userID)
		} else if roleSlug == "supervisor" {
			membershipJoin = " AND EXISTS (SELECT 1 FROM team_users visible_tu WHERE visible_tu.team_id = t.id AND visible_tu.user_id = $2 AND COALESCE(visible_tu.is_supervisor, false) = true)"
			args = append(args, userID)
		}

		rows, err := svc.DB.Query(`
			SELECT t.id, COALESCE(t.name, 'Time'), t.description,
				   COALESCE(t.distribution_rule, 'manual'), COALESCE(t.is_active, true),
				   (SELECT COUNT(*) FROM team_users tu WHERE tu.team_id = t.id) as member_count,
				   (SELECT COUNT(*) FROM conversations c WHERE c.team_id = t.id AND c.company_id = t.company_id AND COALESCE(c.status, 'open') IN ('open', 'in_progress', 'pending')`+conversationVisibility+`) as open_count,
				   (SELECT COALESCE(SUM(COALESCE(c.unread_count, 0)), 0) FROM conversations c WHERE c.team_id = t.id AND c.company_id = t.company_id AND COALESCE(c.status, 'open') IN ('open', 'in_progress', 'pending')`+conversationVisibility+`) as unread_count
			FROM teams t WHERE t.company_id = $1`+membershipJoin+` ORDER BY COALESCE(t.name, 'Time')
		`, args...)
		if err != nil {
			log.Printf("[TEAMS] failed to list teams for company %s: %v", companyID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		defer rows.Close()

		var teams []map[string]interface{}
		for rows.Next() {
			var id, name, distRule string
			var description *string
			var isActive bool
			var memberCount, openCount, unreadCount int
			if err := rows.Scan(&id, &name, &description, &distRule, &isActive, &memberCount, &openCount, &unreadCount); err != nil {
				log.Printf("[TEAMS] failed to scan team for company %s: %v", companyID, err)
				continue
			}
			teams = append(teams, map[string]interface{}{
				"id": id, "name": name, "description": description,
				"distribution_rule": distRule, "is_active": isActive,
				"member_count": memberCount, "open_count": openCount, "unread_count": unreadCount,
			})
		}
		if err := rows.Err(); err != nil {
			log.Printf("[TEAMS] failed to read teams for company %s: %v", companyID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{"teams": teams})
	}
}

func validDistributionRule(rule string) bool {
	switch rule {
	case "manual", "round-robin", "least-busy", "first-available":
		return true
	}
	return false
}

func CreateTeam(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)

		var body struct {
			Name             string `json:"name"`
			Description      string `json:"description"`
			DistributionRule string `json:"distribution_rule"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}

		if body.Name = strings.TrimSpace(body.Name); body.Name == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o nome do time"})
		}
		if body.DistributionRule == "" {
			body.DistributionRule = "manual"
		}
		if !validDistributionRule(body.DistributionRule) {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Regra de distribuição inválida"})
		}

		id := uuid.New().String()
		_, err := svc.DB.Exec(`
			INSERT INTO teams (id, company_id, name, description, distribution_rule)
			VALUES ($1, $2, $3, $4, $5)
		`, id, companyID, body.Name, body.Description, body.DistributionRule)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id, "name": body.Name})
	}
}

func UpdateTeam(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		teamID := c.Params("id")

		var body struct {
			Name             string `json:"name"`
			Description      string `json:"description"`
			DistributionRule string `json:"distribution_rule"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}

		if body.Name = strings.TrimSpace(body.Name); body.Name == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o nome do time"})
		}
		if body.DistributionRule == "" {
			body.DistributionRule = "manual"
		}
		if !validDistributionRule(body.DistributionRule) {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Regra de distribuição inválida"})
		}

		result, err := svc.DB.Exec(`
			UPDATE teams SET name = $1, description = $2, distribution_rule = $3, updated_at = NOW()
			WHERE id = $4 AND company_id = $5
		`, body.Name, body.Description, body.DistributionRule, teamID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		if updated, _ := result.RowsAffected(); updated == 0 {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Time não encontrado"})
		}

		return c.JSON(fiber.Map{"message": "Team updated"})
	}
}

func DeleteTeam(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		teamID := c.Params("id")

		// Conversations and channels of the team stay, just without a team.
		if err := deleteOwnedRecord(svc.DB, "teams", teamID, companyID); err == sql.ErrNoRows {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Time não encontrado"})
		} else if err != nil {
			log.Printf("[TEAMS] failed to delete team %s: %v", teamID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível excluir o time"})
		}

		return c.JSON(fiber.Map{"message": "Team deleted"})
	}
}

func AddTeamMember(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		teamID := c.Params("id")
		companyID := c.Locals("company_id").(string)

		var body struct {
			UserID       string `json:"user_id"`
			IsSupervisor bool   `json:"is_supervisor"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}
		roleSlug, _ := c.Locals("role_slug").(string)
		if roleSlug == "supervisor" {
			body.IsSupervisor = false
		}
		conflictClause := "ON CONFLICT (team_id, user_id) DO UPDATE SET is_supervisor = $4"
		if roleSlug == "supervisor" {
			conflictClause = "ON CONFLICT (team_id, user_id) DO NOTHING"
		}

		result, err := svc.DB.Exec(`
			INSERT INTO team_users (id, team_id, user_id, is_supervisor)
			SELECT $1, t.id, u.id, $4
			FROM teams t JOIN users u ON u.company_id = t.company_id
			WHERE t.id = $2 AND u.id = $3 AND t.company_id = $5
			`+conflictClause+`
		`, uuid.New().String(), teamID, body.UserID, body.IsSupervisor, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		rows, _ := result.RowsAffected()
		if rows == 0 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Time ou usuário inválido"})
		}

		return c.JSON(fiber.Map{"message": "Member added"})
	}
}

func GetTeamMembers(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		rows, err := svc.DB.Query(`
			SELECT u.id, u.name, COALESCE(tu.is_supervisor, false)
			FROM team_users tu
			JOIN teams t ON t.id = tu.team_id
			JOIN users u ON u.id = tu.user_id
			WHERE t.id = $1 AND t.company_id = $2
			ORDER BY u.name
		`, c.Params("id"), c.Locals("company_id"))
		if err != nil {
			log.Printf("[TEAMS] failed to list members of team %s: %v", c.Params("id"), err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível carregar os membros"})
		}
		defer rows.Close()
		members := []fiber.Map{}
		for rows.Next() {
			var id, name string
			var supervisor bool
			if err := rows.Scan(&id, &name, &supervisor); err != nil {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível carregar os membros"})
			}
			members = append(members, fiber.Map{"user_id": id, "name": name, "is_supervisor": supervisor})
		}
		return c.JSON(fiber.Map{"members": members})
	}
}

func RemoveTeamMember(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		teamID := c.Params("id")
		userID := c.Params("userId")
		companyID := c.Locals("company_id").(string)

		// Scoped through teams: addressing team_users by id alone let a
		// request remove a member from another tenant's team.
		if _, err := svc.DB.Exec(`
			DELETE FROM team_users
			WHERE team_id = $1 AND user_id = $2
			  AND EXISTS (SELECT 1 FROM teams t WHERE t.id = $1 AND t.company_id = $3)
		`, teamID, userID, companyID); err != nil {
			log.Printf("[TEAMS] failed to remove member %s from team %s: %v", userID, teamID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to remove member"})
		}
		return c.JSON(fiber.Map{"message": "Member removed"})
	}
}

// ============================================
// CHANNELS
// ============================================

func GetChannels(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)

		rows, err := svc.DB.Query(`
			SELECT id, name, COALESCE(type, 'whatsapp'), COALESCE(status, 'disconnected'),
			       COALESCE(settings, '{}'::jsonb), COALESCE(is_active, true), COALESCE(created_at, NOW())::text
			FROM channels WHERE company_id = $1 ORDER BY created_at DESC
		`, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		defer rows.Close()

		roleSlug, _ := c.Locals("role_slug").(string)
		canManage := middleware.RoleHasPermission(roleSlug, "channels.manage")
		var channels []map[string]interface{}
		for rows.Next() {
			var id, name, chType, status string
			var rawSettings []byte
			var isActive bool
			var createdAt string
			if err := rows.Scan(&id, &name, &chType, &status, &rawSettings, &isActive, &createdAt); err != nil {
				continue
			}
			settings := map[string]interface{}{}
			if canManage {
				settings = sanitizeChannelSettings(rawSettings)
			}
			channels = append(channels, map[string]interface{}{
				"id": id, "name": name, "type": chType, "status": status,
				"settings": settings, "is_active": isActive, "created_at": createdAt,
			})
		}
		if err := rows.Err(); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{"channels": channels})
	}
}

// channelSecretFields are stripped from channel settings before they reach
// the browser. Mailbox passwords were already removed, but the Gmail/Outlook
// OAuth tokens next to them were not — and those are bearer credentials for
// the whole mailbox, handed to every user allowed to view the channel list.
// Applied to every channel type rather than just email, so a secret added by
// a future channel type isn't exposed by default.
var channelSecretFields = []string{
	"password",
	"smtp_password",
	"access_token",
	"refresh_token",
	"token",
	"api_key",
	"apikey",
	"client_secret",
	"secret",
}

func sanitizeChannelSettings(raw []byte) map[string]interface{} {
	settings := map[string]interface{}{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &settings)
	}
	for _, field := range channelSecretFields {
		delete(settings, field)
	}
	return settings
}

// ============================================
// FUNNELS
// ============================================

func GetFunnels(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)

		rows, err := svc.DB.Query(`
			SELECT id, COALESCE(name, 'Funil'), description, COALESCE(is_default, false), COALESCE(is_active, true) FROM funnels
			WHERE company_id = $1 ORDER BY COALESCE(created_at, NOW())
		`, companyID)
		if err != nil {
			log.Printf("[FUNNELS] failed to list funnels for company %s: %v", companyID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		defer rows.Close()

		var funnels []map[string]interface{}
		for rows.Next() {
			var id, name string
			var description *string
			var isDefault, isActive bool
			if err := rows.Scan(&id, &name, &description, &isDefault, &isActive); err != nil {
				continue
			}

			// Get stages
			stageRows, err := svc.DB.Query(`
				SELECT fs.id, COALESCE(fs.name, 'Etapa'), COALESCE(fs.color, '#3B82F6'), COALESCE(fs.position, 0),
					   COALESCE(fs.is_won, false), COALESCE(fs.is_lost, false),
					   (SELECT COUNT(*) FROM deals d WHERE d.stage_id = fs.id AND (d.status = 'open' OR (fs.is_won AND d.status = 'won'))) as deal_count,
					   (SELECT COALESCE(SUM(value), 0) FROM deals d WHERE d.stage_id = fs.id AND (d.status = 'open' OR (fs.is_won AND d.status = 'won'))) as deal_value
				FROM funnel_stages fs WHERE fs.funnel_id = $1 ORDER BY COALESCE(fs.position, 0)
			`, id)

			var stages []map[string]interface{}
			if err != nil {
				log.Printf("[FUNNELS] failed to list stages for funnel %s: %v", id, err)
			} else if stageRows != nil {
				for stageRows.Next() {
					var sID, sName, sColor string
					var pos int
					var isWon, isLost bool
					var dealCount int
					var dealValue float64
					if err := stageRows.Scan(&sID, &sName, &sColor, &pos, &isWon, &isLost, &dealCount, &dealValue); err != nil {
						continue
					}
					stages = append(stages, map[string]interface{}{
						"id": sID, "name": sName, "color": sColor, "position": pos,
						"is_won": isWon, "is_lost": isLost, "deal_count": dealCount, "deal_value": dealValue,
					})
				}
				stageRows.Close()
			}

			funnels = append(funnels, map[string]interface{}{
				"id": id, "name": name, "description": description,
				"is_default": isDefault, "is_active": isActive, "stages": stages,
			})
		}
		if err := rows.Err(); err != nil {
			log.Printf("[FUNNELS] failed to read funnels for company %s: %v", companyID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{"funnels": funnels})
	}
}

func CreateFunnel(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)

		var body struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Stages      []struct {
				Name   string `json:"name"`
				Color  string `json:"color"`
				IsWon  bool   `json:"is_won"`
				IsLost bool   `json:"is_lost"`
			} `json:"stages"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}

		body.Name = strings.TrimSpace(body.Name)
		if body.Name == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o nome do funil"})
		}

		// All or nothing: a funnel missing a stage cannot be repaired later.
		tx, err := svc.DB.Begin()
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível criar o funil"})
		}
		defer tx.Rollback()
		funnelID := uuid.New().String()
		_, err = tx.Exec(`
			INSERT INTO funnels (id, company_id, name, description) VALUES ($1, $2, $3, $4)
		`, funnelID, companyID, body.Name, body.Description)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		for i, stage := range body.Stages {
			color := stage.Color
			if color == "" {
				color = "#3B82F6"
			}
			if _, err := tx.Exec(`
				INSERT INTO funnel_stages (id, funnel_id, name, color, position, is_won, is_lost)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
			`, uuid.New().String(), funnelID, stage.Name, color, i, stage.IsWon, stage.IsLost); err != nil {
				log.Printf("[FUNNELS] failed to create stage %q for funnel %s: %v", stage.Name, funnelID, err)
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível criar o funil"})
			}
		}
		if err := tx.Commit(); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível criar o funil"})
		}

		return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": funnelID, "name": body.Name})
	}
}

type funnelStageInput struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Color  string `json:"color"`
	IsWon  bool   `json:"is_won"`
	IsLost bool   `json:"is_lost"`
}

// saveFunnelStages makes the funnel's stages the given list, in its order.
// A stage left out is removed only when no deal is in it, since a deal must
// always stand in some stage. The answer is a message for the person, or "".
func saveFunnelStages(tx *sql.Tx, funnelID string, stages []funnelStageInput) (string, error) {
	if len(stages) == 0 {
		return "O funil precisa de pelo menos uma etapa", nil
	}
	current := map[string]string{}
	rows, err := tx.Query("SELECT id::text, name FROM funnel_stages WHERE funnel_id = $1", funnelID)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return "", err
		}
		current[id] = name
	}
	rows.Close()
	kept := map[string]bool{}
	for _, stage := range stages {
		if strings.TrimSpace(stage.Name) == "" {
			return "Todas as etapas precisam de nome", nil
		}
		if stage.ID != "" {
			if _, ok := current[stage.ID]; !ok {
				return "Uma das etapas não pertence a este funil. Recarregue a página.", nil
			}
			kept[stage.ID] = true
		}
	}
	for id, name := range current {
		if kept[id] {
			continue
		}
		var deals int
		if err := tx.QueryRow("SELECT COUNT(*) FROM deals WHERE stage_id = $1", id).Scan(&deals); err != nil {
			return "", err
		}
		if deals > 0 {
			return fmt.Sprintf("A etapa \"%s\" tem %d negócio(s). Mova-os para outra etapa antes de removê-la.", name, deals), nil
		}
		if _, err := tx.Exec("DELETE FROM funnel_stages WHERE id = $1", id); err != nil {
			return "", err
		}
	}
	for position, stage := range stages {
		color := stage.Color
		if color == "" {
			color = "#3B82F6"
		}
		name := strings.TrimSpace(stage.Name)
		if stage.ID != "" {
			_, err = tx.Exec(`UPDATE funnel_stages SET name = $1, color = $2, position = $3, is_won = $4, is_lost = $5 WHERE id = $6`,
				name, color, position, stage.IsWon, stage.IsLost, stage.ID)
		} else {
			_, err = tx.Exec(`INSERT INTO funnel_stages (id, funnel_id, name, color, position, is_won, is_lost) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				uuid.New().String(), funnelID, name, color, position, stage.IsWon, stage.IsLost)
		}
		if err != nil {
			return "", err
		}
	}
	return "", nil
}

func UpdateFunnel(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		funnelID := c.Params("id")

		var body struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			// Left out, the stages stay as they are.
			Stages *[]funnelStageInput `json:"stages"`
		}
		if err := c.BodyParser(&body); err != nil || strings.TrimSpace(body.Name) == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o nome do funil"})
		}

		tx, err := svc.DB.Begin()
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível salvar o funil"})
		}
		defer tx.Rollback()
		result, err := tx.Exec("UPDATE funnels SET name = $1, description = $2, updated_at = NOW() WHERE id = $3 AND company_id = $4",
			strings.TrimSpace(body.Name), body.Description, funnelID, companyID)
		if err != nil {
			log.Printf("[FUNNELS] failed to update funnel %s: %v", funnelID, err)
			return storageError(c, err, "Não foi possível salvar o funil")
		}
		if rowsAffected(result) == 0 {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Funil não encontrado"})
		}
		if body.Stages != nil {
			if problem, err := saveFunnelStages(tx, funnelID, *body.Stages); err != nil {
				log.Printf("[FUNNELS] failed to save stages of funnel %s: %v", funnelID, err)
				return storageError(c, err, "Não foi possível salvar o funil")
			} else if problem != "" {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": problem})
			}
		}
		if err := tx.Commit(); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível salvar o funil"})
		}

		return c.JSON(fiber.Map{"message": "Funil salvo"})
	}
}

func DeleteFunnel(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		funnelID := c.Params("id")

		if err := deleteOwnedRecord(svc.DB, "funnels", funnelID, companyID,
			"DELETE FROM deals WHERE funnel_id = $1 OR stage_id IN (SELECT id FROM funnel_stages WHERE funnel_id = $1)"); err == sql.ErrNoRows {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Funil não encontrado"})
		} else if err != nil {
			log.Printf("[FUNNELS] failed to delete funnel %s: %v", funnelID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to delete funnel"})
		}
		return c.JSON(fiber.Map{"message": "Funnel deleted"})
	}
}

// ============================================
// DEALS
// ============================================

func GetDeals(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		funnelID := c.Query("funnel_id")
		stageID := c.Query("stage_id")
		contactID := c.Query("contact_id")

		query := `
			SELECT d.id, COALESCE(d.title, 'Negocio'), COALESCE(d.value, 0), COALESCE(d.status, 'open'), d.funnel_id, d.stage_id,
				   c.name as contact_name, u.name as assigned_to_name, f.name as funnel_name, fs.name as stage_name, COALESCE(d.loss_reason, '')
			FROM deals d
			LEFT JOIN contacts c ON d.contact_id = c.id
			LEFT JOIN users u ON d.assigned_to = u.id
			LEFT JOIN funnels f ON d.funnel_id = f.id
			LEFT JOIN funnel_stages fs ON d.stage_id = fs.id
			WHERE d.company_id = $1
		`
		args := []interface{}{companyID}
		idx := 2

		if funnelID != "" {
			query += fmt.Sprintf(" AND d.funnel_id = $%d", idx)
			args = append(args, funnelID)
			idx++
		}
		if stageID != "" {
			query += fmt.Sprintf(" AND d.stage_id = $%d", idx)
			args = append(args, stageID)
			idx++
		}
		if contactID != "" {
			query += fmt.Sprintf(" AND d.contact_id = $%d", idx)
			args = append(args, contactID)
			idx++
		}

		query += " ORDER BY d.created_at DESC"

		rows, err := svc.DB.Query(query, args...)
		if err != nil {
			log.Printf("[DEALS] failed to list deals for company %s: %v", companyID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		defer rows.Close()

		var deals []map[string]interface{}
		for rows.Next() {
			var id, title, status, lossReason string
			var funnelIDVal, stageIDVal *string
			var value float64
			var contactName, assignedToName, funnelName, stageName *string
			if err := rows.Scan(&id, &title, &value, &status, &funnelIDVal, &stageIDVal, &contactName, &assignedToName, &funnelName, &stageName, &lossReason); err != nil {
				continue
			}
			deals = append(deals, map[string]interface{}{
				"id": id, "title": title, "value": value, "status": status,
				"funnel_id": funnelIDVal, "stage_id": stageIDVal, "contact_name": contactName,
				"assigned_to_name": assignedToName, "funnel_name": funnelName, "stage_name": stageName,
				"loss_reason": lossReason,
			})
		}
		if err := rows.Err(); err != nil {
			log.Printf("[DEALS] failed to read deals for company %s: %v", companyID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{"deals": deals})
	}
}

// deleteOwnedRecord deletes a tenant's record together with what points at it:
// optional references are cleared and mandatory ones removed. A plain DELETE
// was refused by the database as soon as the record had been used once.
// Statements in before run first, with the record id as $1.
func deleteOwnedRecord(db *sql.DB, table, id, companyID string, before ...string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var lockedID string
	if err := tx.QueryRow("SELECT id FROM "+quoteIdentifier(table)+" WHERE id = $1 AND company_id = $2 FOR UPDATE", id, companyID).Scan(&lockedID); err != nil {
		return err
	}
	for _, statement := range before {
		if _, err := tx.Exec(statement, id); err != nil {
			return err
		}
	}
	if err := cleanupForeignKeyReferences(tx, table, id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM "+quoteIdentifier(table)+" WHERE id = $1 AND company_id = $2", id, companyID); err != nil {
		return err
	}
	return tx.Commit()
}

// belongsToCompany reports whether an id supplied in a request body really
// belongs to the caller's tenant.
//
// Ids that arrive from the client were written straight into rows without
// this check, so a request could point its own record at another tenant's
// funnel, stage, contact, user or channel. The queries are selected by a
// switch rather than built from the table name, and anything unrecognised
// denies, so this can't become a SQL-injection hole later.
func belongsToCompany(db *sql.DB, table, id, companyID string) bool {
	if id == "" || companyID == "" {
		return false
	}
	var query string
	switch table {
	case "funnels":
		query = `SELECT EXISTS (SELECT 1 FROM funnels WHERE id = $1 AND company_id = $2)`
	case "funnel_stages":
		query = `SELECT EXISTS (
			SELECT 1 FROM funnel_stages s
			JOIN funnels f ON f.id = s.funnel_id
			WHERE s.id = $1 AND f.company_id = $2
		)`
	case "contacts":
		query = `SELECT EXISTS (SELECT 1 FROM contacts WHERE id = $1 AND company_id = $2)`
	case "customer_companies":
		query = `SELECT EXISTS (SELECT 1 FROM customer_companies WHERE id = $1 AND company_id = $2)`
	case "users":
		query = `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1 AND company_id = $2)`
	case "channels":
		query = `SELECT EXISTS (SELECT 1 FROM channels WHERE id = $1 AND company_id = $2)`
	case "teams":
		query = `SELECT EXISTS (SELECT 1 FROM teams WHERE id = $1 AND company_id = $2)`
	default:
		return false
	}

	var exists bool
	if err := db.QueryRow(query, id, companyID).Scan(&exists); err != nil {
		log.Printf("[TENANT] ownership check failed for %s %s: %v", table, id, err)
		return false
	}
	return exists
}

func CreateDeal(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)

		var body struct {
			FunnelID   string  `json:"funnel_id"`
			StageID    string  `json:"stage_id"`
			ContactID  string  `json:"contact_id"`
			Title      string  `json:"title"`
			Value      float64 `json:"value"`
			AssignedTo string  `json:"assigned_to"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}

		body.Title = strings.TrimSpace(body.Title)
		if body.Title == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o título da oportunidade"})
		}
		if body.Value < 0 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "O valor não pode ser negativo"})
		}

		var stageInFunnel bool
		_ = svc.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM funnel_stages WHERE id::text = $1 AND funnel_id::text = $2)`, body.StageID, body.FunnelID).Scan(&stageInFunnel)
		if !stageInFunnel || !belongsToCompany(svc.DB, "funnels", body.FunnelID, companyID) {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Funil ou etapa inválidos"})
		}

		id := uuid.New().String()

		// Use NULL for empty optional UUIDs
		var contactID, assignedTo interface{}
		if body.ContactID != "" {
			if !belongsToCompany(svc.DB, "contacts", body.ContactID, companyID) {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Contato inválido"})
			}
			contactID = body.ContactID
		}
		// Auto-assign to current user if not specified
		if body.AssignedTo != "" {
			if !belongsToCompany(svc.DB, "users", body.AssignedTo, companyID) {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Responsável inválido"})
			}
			assignedTo = body.AssignedTo
		} else {
			assignedTo = userID
		}

		_, err := svc.DB.Exec(`
			INSERT INTO deals (id, company_id, funnel_id, stage_id, contact_id, title, value, assigned_to, status, won_at, lost_at)
			SELECT $1, $2, $3, s.id, $5, $6, $7, $8,
				CASE WHEN s.is_won THEN 'won' WHEN s.is_lost THEN 'lost' ELSE 'open' END,
				CASE WHEN s.is_won THEN NOW() END, CASE WHEN s.is_lost THEN NOW() END
			FROM funnel_stages s WHERE s.id = $4
		`, id, companyID, body.FunnelID, body.StageID, contactID, body.Title, body.Value, assignedTo)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		safe.Go("bot-funnel-stage", func() { svc.Bot.TriggerFunnelStage(companyID, id) })

		return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id})
	}
}

func UpdateDeal(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		dealID := c.Params("id")

		var body struct {
			Title      string   `json:"title"`
			Value      *float64 `json:"value"`
			Status     string   `json:"status"`
			LossReason string   `json:"loss_reason"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}
		switch body.Status {
		case "", "open", "won", "lost":
		default:
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Situação inválida"})
		}

		body.Title = strings.TrimSpace(body.Title)
		if body.Value != nil && *body.Value < 0 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "O valor não pode ser negativo"})
		}

		result, err := svc.DB.Exec(`
			UPDATE deals SET title = COALESCE(NULLIF($1, ''), title), value = COALESCE($2, value),
			status = COALESCE(NULLIF($3, ''), status),
			loss_reason = CASE WHEN $3 IN ('open', 'won') THEN NULL ELSE COALESCE(NULLIF($4, ''), loss_reason) END,
			won_at = CASE WHEN $3 = 'won' THEN COALESCE(won_at, NOW()) WHEN $3 IN ('open', 'lost') THEN NULL ELSE won_at END,
			lost_at = CASE WHEN $3 = 'lost' THEN COALESCE(lost_at, NOW()) WHEN $3 IN ('open', 'won') THEN NULL ELSE lost_at END,
			updated_at = NOW()
			WHERE id = $5 AND company_id = $6
		`, body.Title, body.Value, body.Status, body.LossReason, dealID, companyID)
		if err != nil {
			log.Printf("[DEALS] failed to update deal %s: %v", dealID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível salvar a oportunidade"})
		}
		if updated, _ := result.RowsAffected(); updated == 0 {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Oportunidade não encontrada"})
		}

		return c.JSON(fiber.Map{"message": "Deal updated"})
	}
}

func MoveDealStage(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		dealID := c.Params("id")

		var body struct {
			StageID string `json:"stage_id"`
		}
		c.BodyParser(&body)

		var sameFunnel bool
		_ = svc.DB.QueryRow(`
			SELECT EXISTS (
				SELECT 1 FROM deals d JOIN funnel_stages s ON s.funnel_id = d.funnel_id
				WHERE d.id::text = $1 AND d.company_id = $2 AND s.id::text = $3
			)`, dealID, companyID, body.StageID).Scan(&sameFunnel)
		if !sameFunnel {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Etapa inválida"})
		}

		if err := services.MoveDeal(svc.DB, companyID, dealID, body.StageID); err != nil {
			log.Printf("[DEALS] failed to move deal %s: %v", dealID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to move deal"})
		}

		safe.Go("bot-funnel-stage", func() { svc.Bot.TriggerFunnelStage(companyID, dealID) })

		return c.JSON(fiber.Map{"message": "Deal moved"})
	}
}

// ============================================
// BOT FLOWS
// ============================================

// UploadBotMedia stores a file sent by a bot block.
func UploadBotMedia(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var body struct {
			MediaBase64 string `json:"media_base64"`
			FileName    string `json:"file_name"`
		}
		if err := c.BodyParser(&body); err != nil || body.MediaBase64 == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Selecione um arquivo"})
		}
		savedName, fileType, err := saveWidgetUpload(body.MediaBase64, body.FileName, svc.Config.ClamAVAddr)
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}
		return c.Status(fiber.StatusCreated).JSON(fiber.Map{"url": "/uploads/" + savedName, "type": fileType})
	}
}

func GetBotFlows(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)

		rows, err := svc.DB.Query(`
			SELECT id, name, COALESCE(bot_name, 'Assistente'), description, trigger_type, trigger_value,
			       is_active, priority, stop_on_match, nodes, edges, created_at,
			       COALESCE(lifecycle_status, 'draft'), COALESCE(current_version, 1), published_version
			FROM bot_flows WHERE company_id = $1 ORDER BY priority DESC, created_at ASC
		`, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		defer rows.Close()

		var flows []map[string]interface{}
		for rows.Next() {
			var id, name, botName, triggerType string
			var description, triggerValue *string
			var isActive bool
			var priority int
			var stopOnMatch bool
			var nodes, edges json.RawMessage
			var createdAt string
			var lifecycleStatus string
			var currentVersion int
			var publishedVersion sql.NullInt64
			rows.Scan(&id, &name, &botName, &description, &triggerType, &triggerValue, &isActive, &priority, &stopOnMatch, &nodes, &edges, &createdAt, &lifecycleStatus, &currentVersion, &publishedVersion)
			flows = append(flows, map[string]interface{}{
				"id": id, "name": name, "description": description,
				"bot_name":     botName,
				"trigger_type": triggerType, "trigger_value": triggerValue,
				"is_active": isActive, "priority": priority, "stop_on_match": stopOnMatch, "nodes": nodes, "edges": edges,
				"created_at":       createdAt,
				"lifecycle_status": lifecycleStatus, "current_version": currentVersion,
				"published_version": nullableInt64Value(publishedVersion),
			})
		}

		return c.JSON(fiber.Map{"flows": flows})
	}
}

func GetBotFlow(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		flowID := c.Params("id")

		var id, name, botName, triggerType string
		var description, triggerValue *string
		var isActive, stopOnMatch bool
		var priority int
		var nodes, edges json.RawMessage
		var createdAt string
		var lifecycleStatus string
		var currentVersion int
		var publishedVersion sql.NullInt64

		err := svc.DB.QueryRow(`
			SELECT id, name, COALESCE(bot_name, 'Assistente'), description, trigger_type, trigger_value,
			       is_active, priority, stop_on_match, nodes, edges, created_at,
			       COALESCE(lifecycle_status, 'draft'), COALESCE(current_version, 1), published_version
			FROM bot_flows
			WHERE id = $1 AND company_id = $2
		`, flowID, companyID).Scan(&id, &name, &botName, &description, &triggerType, &triggerValue, &isActive, &priority, &stopOnMatch, &nodes, &edges, &createdAt, &lifecycleStatus, &currentVersion, &publishedVersion)
		if err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Fluxo não encontrado"})
		}

		return c.JSON(fiber.Map{
			"id": id, "name": name, "description": description,
			"bot_name":     botName,
			"trigger_type": triggerType, "trigger_value": triggerValue,
			"is_active": isActive, "priority": priority, "stop_on_match": stopOnMatch,
			"nodes": nodes, "edges": edges, "created_at": createdAt,
			"lifecycle_status": lifecycleStatus, "current_version": currentVersion,
			"published_version": nullableInt64Value(publishedVersion),
		})
	}
}

// looseText also accepts a number: the screen sends the minutes of an
// inactivity flow as one.
type looseText string

func (t *looseText) UnmarshalJSON(raw []byte) error {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		text = string(raw)
	}
	*t = looseText(text)
	return nil
}

func CreateBotFlow(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)

		var body struct {
			Name         string          `json:"name"`
			BotName      string          `json:"bot_name"`
			Description  string          `json:"description"`
			TriggerType  string          `json:"trigger_type"`
			TriggerValue looseText       `json:"trigger_value"`
			Priority     int             `json:"priority"`
			StopOnMatch  *bool           `json:"stop_on_match"`
			Nodes        json.RawMessage `json:"nodes"`
			Edges        json.RawMessage `json:"edges"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}

		if body.Name = strings.TrimSpace(body.Name); body.Name == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o nome do fluxo"})
		}
		if body.Nodes == nil {
			body.Nodes = json.RawMessage("[]")
		}
		if body.Edges == nil {
			body.Edges = json.RawMessage("[]")
		}
		if body.Priority == 0 {
			body.Priority = defaultBotFlowPriority(body.TriggerType)
		}
		if strings.TrimSpace(body.BotName) == "" {
			body.BotName = "Assistente"
		}
		stopOnMatch := true
		if body.StopOnMatch != nil {
			stopOnMatch = *body.StopOnMatch
		}

		id := uuid.New().String()
		_, err := svc.DB.Exec(`
			INSERT INTO bot_flows (id, company_id, name, bot_name, description, trigger_type, trigger_value, priority, stop_on_match, nodes, edges)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		`, id, companyID, body.Name, body.BotName, body.Description, body.TriggerType, body.TriggerValue, body.Priority, stopOnMatch, body.Nodes, body.Edges)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id})
	}
}

func UpdateBotFlow(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		flowID := c.Params("id")

		// Whatever is left out keeps its current value.
		var body struct {
			Name         string          `json:"name"`
			BotName      string          `json:"bot_name"`
			Description  *string         `json:"description"`
			TriggerType  string          `json:"trigger_type"`
			TriggerValue *looseText      `json:"trigger_value"`
			Priority     int             `json:"priority"`
			StopOnMatch  *bool           `json:"stop_on_match"`
			// false turns the flow off; turning it on takes a publish.
			IsActive *bool           `json:"is_active"`
			Nodes    json.RawMessage `json:"nodes"`
			Edges    json.RawMessage `json:"edges"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}
		if body.Priority == 0 && body.TriggerType != "" {
			body.Priority = defaultBotFlowPriority(body.TriggerType)
		}

		result, err := svc.DB.Exec(`
			UPDATE bot_flows SET
			name = COALESCE(NULLIF($1, ''), name), bot_name = COALESCE(NULLIF($2, ''), bot_name),
			description = COALESCE($3, description),
			trigger_type = COALESCE(NULLIF($4, ''), trigger_type), trigger_value = COALESCE($5, trigger_value),
			is_active = is_active AND COALESCE($12, true),
			lifecycle_status = CASE WHEN is_active AND COALESCE($12, true) AND published_version IS NOT NULL THEN 'published_with_draft' ELSE 'draft' END,
			priority = COALESCE(NULLIF($6, 0), priority), stop_on_match = COALESCE($7, stop_on_match),
			nodes = COALESCE(NULLIF(NULLIF($8, ''), 'null')::jsonb, nodes), edges = COALESCE(NULLIF(NULLIF($9, ''), 'null')::jsonb, edges),
			current_version = current_version + 1, updated_at = NOW()
			WHERE id = $10 AND company_id = $11
		`, strings.TrimSpace(body.Name), strings.TrimSpace(body.BotName), body.Description, body.TriggerType, body.TriggerValue,
			body.Priority, body.StopOnMatch, string(body.Nodes), string(body.Edges), flowID, companyID, body.IsActive)
		if err != nil {
			log.Printf("[BOT] failed to save flow %s: %v", flowID, err)
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao salvar rascunho"})
		}
		affected, _ := result.RowsAffected()
		if affected == 0 {
			return c.Status(404).JSON(fiber.Map{"error": "Fluxo não encontrado"})
		}
		if body.IsActive != nil && !*body.IsActive {
			services.EndWaitingExecutions(svc.DB, companyID, flowID)
		}
		_, _ = svc.DB.Exec(`
			INSERT INTO bot_flow_versions
				(id, flow_id, company_id, version, name, bot_name, description, trigger_type,
				 trigger_value, priority, stop_on_match, nodes, edges, created_by)
			SELECT $1, id, company_id, current_version, name, bot_name, description, trigger_type,
			       trigger_value, priority, stop_on_match, nodes, edges, $4
			FROM bot_flows WHERE id = $2 AND company_id = $3
			ON CONFLICT (flow_id, version) DO NOTHING
		`, uuid.New().String(), flowID, companyID, c.Locals("user_id"))

		return c.JSON(fiber.Map{"message": "Rascunho salvo"})
	}
}

func PublishBotFlow(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		flowID := c.Params("id")
		userID := c.Locals("user_id").(string)
		tx, err := svc.DB.Begin()
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao publicar"})
		}
		defer tx.Rollback()
		var nodes, edges []byte
		if err := tx.QueryRow("SELECT COALESCE(nodes, '[]'::jsonb), COALESCE(edges, '[]'::jsonb) FROM bot_flows WHERE id = $1 AND company_id = $2", flowID, companyID).Scan(&nodes, &edges); err == nil {
			if problem := services.FlowProblem(nodes, edges); problem != "" {
				return c.Status(400).JSON(fiber.Map{"error": problem})
			}
		}
		_, err = tx.Exec(`
			INSERT INTO bot_flow_versions
				(id, flow_id, company_id, version, name, bot_name, description, trigger_type,
				 trigger_value, priority, stop_on_match, nodes, edges, created_by)
			SELECT $1, id, company_id, current_version, name, bot_name, description, trigger_type,
			       trigger_value, priority, stop_on_match, nodes, edges, $4
			FROM bot_flows WHERE id = $2 AND company_id = $3
			ON CONFLICT (flow_id, version) DO UPDATE SET
				name = EXCLUDED.name, bot_name = EXCLUDED.bot_name, description = EXCLUDED.description,
				trigger_type = EXCLUDED.trigger_type,
				trigger_value = EXCLUDED.trigger_value, nodes = EXCLUDED.nodes,
				edges = EXCLUDED.edges, priority = EXCLUDED.priority,
				stop_on_match = EXCLUDED.stop_on_match, created_by = EXCLUDED.created_by
		`, uuid.New().String(), flowID, companyID, userID)
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao versionar fluxo"})
		}
		result, err := tx.Exec(`
			UPDATE bot_flows SET lifecycle_status = 'published', is_active = true,
				published_version = current_version, published_at = NOW(),
				published_by = $3, updated_at = NOW()
			WHERE id = $1 AND company_id = $2
			  AND jsonb_array_length(COALESCE(nodes, '[]'::jsonb)) > 0
		`, flowID, companyID, userID)
		if err != nil || rowsAffected(result) == 0 {
			return c.Status(400).JSON(fiber.Map{"error": "Adicione e salve os blocos antes de publicar"})
		}
		if err = tx.Commit(); err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao confirmar publicação"})
		}
		logAuditEvent(svc.DB, c, "automation.publish", "bot_flow", flowID, nil)
		return c.JSON(fiber.Map{"message": "Automação publicada"})
	}
}

func UnpublishBotFlow(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		result, err := svc.DB.Exec(`
			UPDATE bot_flows SET is_active = false, lifecycle_status = 'draft', updated_at = NOW()
			WHERE id = $1 AND company_id = $2
		`, c.Params("id"), companyID)
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao desativar automação"})
		}
		if affected, _ := result.RowsAffected(); affected == 0 {
			return c.Status(404).JSON(fiber.Map{"error": "Fluxo não encontrado"})
		}
		services.EndWaitingExecutions(svc.DB, companyID, c.Params("id"))
		logAuditEvent(svc.DB, c, "automation.unpublish", "bot_flow", c.Params("id"), nil)
		return c.JSON(fiber.Map{"message": "Automação desativada"})
	}
}

func GetBotFlowVersions(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		rows, err := svc.DB.Query(`
			SELECT v.version, v.name, v.created_at, COALESCE(u.name, '')
			FROM bot_flow_versions v
			LEFT JOIN users u ON u.id = v.created_by
			WHERE v.flow_id = $1 AND v.company_id = $2
			ORDER BY v.version DESC
		`, c.Params("id"), c.Locals("company_id"))
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao carregar versões"})
		}
		defer rows.Close()
		items := []fiber.Map{}
		for rows.Next() {
			var version int
			var name, userName string
			var createdAt time.Time
			if rows.Scan(&version, &name, &createdAt, &userName) == nil {
				items = append(items, fiber.Map{"version": version, "name": name, "created_at": createdAt, "created_by": userName})
			}
		}
		return c.JSON(fiber.Map{"versions": items})
	}
}

func RollbackBotFlow(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		version := c.Params("version")
		result, err := svc.DB.Exec(`
			UPDATE bot_flows flow SET
				name = version.name, bot_name = COALESCE(version.bot_name, flow.bot_name),
				description = COALESCE(version.description, flow.description),
				trigger_type = version.trigger_type,
				trigger_value = version.trigger_value, nodes = version.nodes,
				edges = version.edges, current_version = flow.current_version + 1,
				priority = COALESCE(version.priority, flow.priority),
				stop_on_match = COALESCE(version.stop_on_match, flow.stop_on_match),
				lifecycle_status = CASE WHEN flow.published_version IS NULL THEN 'draft' ELSE 'published_with_draft' END,
				updated_at = NOW()
			FROM bot_flow_versions version
			WHERE flow.id = $1 AND flow.company_id = $2
			  AND version.flow_id = flow.id AND version.version = $3::int
		`, c.Params("id"), c.Locals("company_id"), version)
		if err != nil || rowsAffected(result) == 0 {
			return c.Status(404).JSON(fiber.Map{"error": "Versão não encontrada"})
		}
		logAuditEvent(svc.DB, c, "automation.rollback", "bot_flow", c.Params("id"), fiber.Map{"version": version})
		return c.JSON(fiber.Map{"message": "Versão restaurada como rascunho"})
	}
}

func SimulateBotFlow(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var nodes, edges json.RawMessage
		err := svc.DB.QueryRow(`
			SELECT COALESCE(nodes, '[]'::jsonb), COALESCE(edges, '[]'::jsonb)
			FROM bot_flows WHERE id = $1 AND company_id = $2
		`, c.Params("id"), c.Locals("company_id")).Scan(&nodes, &edges)
		if err != nil {
			return c.Status(404).JSON(fiber.Map{"error": "Fluxo não encontrado"})
		}
		var nodeItems []map[string]interface{}
		var edgeItems []map[string]interface{}
		_ = json.Unmarshal(nodes, &nodeItems)
		_ = json.Unmarshal(edges, &edgeItems)
		nodeByID := make(map[string]map[string]interface{}, len(nodeItems))
		incoming := make(map[string]int)
		outgoing := make(map[string][]string)
		errors := []string{}
		for _, node := range nodeItems {
			id, _ := node["id"].(string)
			if id == "" {
				errors = append(errors, "Existe um bloco sem identificador")
				continue
			}
			if _, exists := nodeByID[id]; exists {
				errors = append(errors, "Identificador de bloco duplicado: "+id)
			}
			nodeByID[id] = node
		}
		for _, edge := range edgeItems {
			source, _ := edge["source"].(string)
			target, _ := edge["target"].(string)
			if nodeByID[source] == nil || nodeByID[target] == nil {
				errors = append(errors, "Existe uma conexão apontando para bloco inexistente")
				continue
			}
			outgoing[source] = append(outgoing[source], target)
			incoming[target]++
		}
		startID := ""
		for _, node := range nodeItems {
			id, _ := node["id"].(string)
			if incoming[id] == 0 {
				startID = id
				break
			}
		}
		trace := make([]fiber.Map, 0, len(nodeItems))
		visited := map[string]bool{}
		currentID := startID
		for len(trace) <= len(nodeItems) && currentID != "" {
			if visited[currentID] {
				// Going back to a menu is normal: the flow stops there and
				// waits for the customer. Only a loop nothing interrupts is
				// a mistake.
				inLoop, waits := false, false
				for _, step := range trace {
					inLoop = inLoop || step["node_id"] == currentID
					waits = waits || (inLoop && services.FlowNodeWaits(nodeByID[step["node_id"].(string)]))
				}
				if !waits {
					errors = append(errors, "Os blocos se repetem sem esperar resposta do cliente, a partir do bloco "+currentID)
				}
				break
			}
			visited[currentID] = true
			node := nodeByID[currentID]
			trace = append(trace, fiber.Map{
				"step": len(trace) + 1, "node_id": currentID, "type": node["type"],
				"status": "simulated", "side_effects": false,
			})
			next := outgoing[currentID]
			if len(next) > 1 {
				trace[len(trace)-1]["branches"] = next
			}
			if len(next) == 0 {
				currentID = ""
			} else {
				currentID = next[0]
			}
		}
		if len(nodeItems) > 0 && startID == "" {
			errors = append(errors, "Não foi possível identificar o início do fluxo")
		}
		return c.JSON(fiber.Map{
			"valid": len(nodeItems) > 0 && len(errors) == 0, "nodes": len(nodeItems), "edges": len(edgeItems),
			"trace": trace, "errors": errors, "message": "Simulação concluída sem executar envios ou alterações",
		})
	}
}

func GetBotExecutionHistory(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		rows, err := svc.DB.Query(`
			SELECT be.id, be.status, be.started_at, be.completed_at,
			       COALESCE(conv.subject, ''), COALESCE(contact.name, contact.phone, contact.email, '')
			FROM bot_executions be
			JOIN bot_flows bf ON bf.id = be.flow_id
			LEFT JOIN conversations conv ON conv.id = be.conversation_id
			LEFT JOIN contacts contact ON contact.id = be.contact_id
			WHERE bf.id = $1 AND bf.company_id = $2
			ORDER BY be.started_at DESC LIMIT 100
		`, c.Params("id"), c.Locals("company_id"))
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao carregar execuções"})
		}
		defer rows.Close()
		items := []fiber.Map{}
		for rows.Next() {
			var id, status, subject, contact string
			var startedAt time.Time
			var completedAt sql.NullTime
			if rows.Scan(&id, &status, &startedAt, &completedAt, &subject, &contact) == nil {
				items = append(items, fiber.Map{"id": id, "status": status, "started_at": startedAt, "completed_at": nullableTimeValue(completedAt), "subject": subject, "contact": contact})
			}
		}
		if len(items) == 0 {
			return c.JSON(fiber.Map{"executions": items})
		}
		executionIDs := make([]string, 0, len(items))
		indexByID := make(map[string]int, len(items))
		for index, item := range items {
			id := item["id"].(string)
			executionIDs = append(executionIDs, id)
			indexByID[id] = index
			items[index]["events"] = []fiber.Map{}
		}
		eventRows, err := svc.DB.Query(`
			SELECT execution_id, node_id, event_type, status, COALESCE(error_message, ''), created_at
			FROM bot_execution_events
			WHERE company_id = $1 AND execution_id = ANY($2::uuid[])
			ORDER BY created_at
		`, c.Locals("company_id"), "{"+strings.Join(executionIDs, ",")+"}")
		if err == nil {
			defer eventRows.Close()
			for eventRows.Next() {
				var executionID, eventType, status, errorMessage string
				var nodeID sql.NullString
				var createdAt time.Time
				if eventRows.Scan(&executionID, &nodeID, &eventType, &status, &errorMessage, &createdAt) == nil {
					index := indexByID[executionID]
					events := items[index]["events"].([]fiber.Map)
					items[index]["events"] = append(events, fiber.Map{
						"node_id": nullableStringMapValue(nodeID), "event_type": eventType,
						"status": status, "error": errorMessage, "created_at": createdAt,
					})
				}
			}
		}
		return c.JSON(fiber.Map{"executions": items})
	}
}

func DuplicateBotFlow(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		flowID := c.Params("id")

		var name, botName, description, triggerType, triggerValue string
		var priority int
		var stopOnMatch bool
		var nodes, edges json.RawMessage

		err := svc.DB.QueryRow(`
			SELECT name, COALESCE(bot_name, 'Assistente'), COALESCE(description, ''), trigger_type, COALESCE(trigger_value, ''),
			       COALESCE(priority, 10), COALESCE(stop_on_match, true), COALESCE(nodes, '[]'::jsonb), COALESCE(edges, '[]'::jsonb)
			FROM bot_flows
			WHERE id = $1 AND company_id = $2
		`, flowID, companyID).Scan(&name, &botName, &description, &triggerType, &triggerValue, &priority, &stopOnMatch, &nodes, &edges)
		if err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Fluxo não encontrado"})
		}

		newID := uuid.New().String()
		newName := strings.TrimSpace(name) + " (cópia)"
		_, err = svc.DB.Exec(`
			INSERT INTO bot_flows (id, company_id, name, bot_name, description, trigger_type, trigger_value, is_active, priority, stop_on_match, nodes, edges)
			VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), false, $8, $9, $10, $11)
		`, newID, companyID, newName, botName, description, triggerType, triggerValue, priority, stopOnMatch, nodes, edges)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": newID, "name": newName})
	}
}

func DeleteBotFlow(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		flowID := c.Params("id")

		services.EndWaitingExecutions(svc.DB, companyID, flowID)
		if err := deleteOwnedRecord(svc.DB, "bot_flows", flowID, companyID); err == sql.ErrNoRows {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Automação não encontrada"})
		} else if err != nil {
			log.Printf("[BOT_FLOWS] failed to delete flow %s: %v", flowID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to delete flow"})
		}
		return c.JSON(fiber.Map{"message": "Flow deleted"})
	}
}

func defaultBotFlowPriority(triggerType string) int {
	switch triggerType {
	case "off_hours", "trigger_off_hours":
		return 100
	case "no_response", "trigger_no_response":
		return 80
	case "new_conversation", "trigger_new_conversation", "trigger_inbox_message":
		return 10
	default:
		return 20
	}
}

// ============================================
// CAMPAIGNS
// ============================================

type campaignMessageItem struct {
	Type          string `json:"type"`
	Content       string `json:"content"`
	MediaURL      string `json:"media_url"`
	MediaBase64   string `json:"media_base64,omitempty"`
	MediaFileName string `json:"media_filename,omitempty"`
}

func GetCampaigns(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)

		rows, err := svc.DB.Query(`
			SELECT c.id, c.name, c.status, COALESCE(c.message_content, ''), COALESCE(c.message_type, 'text'), c.media_url,
				   COALESCE(c.send_speed, 30),
				   COALESCE(NULLIF(stats.total_contacts, 0), c.total_contacts, 0) AS total_contacts,
				   COALESCE(stats.sent_count, c.sent_count, 0) AS sent_count,
				   COALESCE(stats.delivered_count, c.delivered_count, 0) AS delivered_count,
				   COALESCE(stats.read_count, c.read_count, 0) AS read_count,
				   COALESCE(stats.replied_count, c.replied_count, 0) AS replied_count,
				   COALESCE(stats.failed_count, c.failed_count, 0) AS failed_count,
				   c.scheduled_at, c.created_at, COALESCE(c.variables, '[]'::jsonb),
				   COALESCE(c.timezone, 'America/Sao_Paulo'), COALESCE(c.approval_status, 'draft'),
				   COALESCE(c.frequency_cap_days, 0)
			FROM campaigns c
			LEFT JOIN (
				SELECT campaign_id,
					   COUNT(*)::int AS total_contacts,
					   COUNT(*) FILTER (WHERE status IN ('sent', 'delivered', 'read', 'replied'))::int AS sent_count,
					   COUNT(*) FILTER (WHERE status IN ('delivered', 'read', 'replied'))::int AS delivered_count,
					   COUNT(*) FILTER (WHERE status IN ('read', 'replied'))::int AS read_count,
					   COUNT(*) FILTER (WHERE status = 'replied')::int AS replied_count,
					   COUNT(*) FILTER (WHERE status = 'failed')::int AS failed_count
				FROM campaign_contacts
				GROUP BY campaign_id
			) stats ON stats.campaign_id = c.id
			WHERE c.company_id = $1
			ORDER BY c.created_at DESC
		`, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		defer rows.Close()

		var campaigns []map[string]interface{}
		for rows.Next() {
			var id, name, status, msgContent, msgType string
			var mediaURL sql.NullString
			var total, sent, delivered, read, replied, failed, sendSpeed int
			var frequencyCapDays int
			var scheduledAt, createdAt sql.NullTime
			var variables []byte
			var timezone, approvalStatus string
			if err := rows.Scan(&id, &name, &status, &msgContent, &msgType, &mediaURL, &sendSpeed, &total, &sent, &delivered, &read, &replied, &failed, &scheduledAt, &createdAt, &variables, &timezone, &approvalStatus, &frequencyCapDays); err != nil {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
			}
			contentItems := campaignItemsFromStored(json.RawMessage(variables), msgContent, msgType, mediaURL.String)
			campaigns = append(campaigns, map[string]interface{}{
				"id": id, "name": name, "status": status, "message_content": msgContent, "message_type": msgType, "media_url": mediaURL.String, "send_speed": sendSpeed,
				"total_contacts": total, "sent_count": sent, "delivered_count": delivered,
				"read_count": read, "replied_count": replied, "failed_count": failed,
				"scheduled_at": nullableTimeValue(scheduledAt), "created_at": nullableTimeValue(createdAt), "content_items": contentItems,
				"timezone": timezone, "approval_status": approvalStatus, "frequency_cap_days": frequencyCapDays,
			})
		}

		return c.JSON(fiber.Map{"campaigns": campaigns})
	}
}

func normalizeCampaignItems(items []campaignMessageItem, legacyContent, legacyType, legacyMediaURL, legacyMediaBase64, legacyMediaFileName string, allowExistingMedia bool, clamAVAddr string) ([]campaignMessageItem, error) {
	if len(items) == 0 {
		items = []campaignMessageItem{{
			Type:          legacyType,
			Content:       legacyContent,
			MediaURL:      legacyMediaURL,
			MediaBase64:   legacyMediaBase64,
			MediaFileName: legacyMediaFileName,
		}}
	}

	normalized := make([]campaignMessageItem, 0, len(items))
	for _, item := range items {
		item.Type = strings.TrimSpace(strings.ToLower(item.Type))
		item.Content = strings.TrimSpace(item.Content)
		item.MediaURL = strings.TrimSpace(item.MediaURL)
		item.MediaBase64 = strings.TrimSpace(item.MediaBase64)
		item.MediaFileName = strings.TrimSpace(item.MediaFileName)
		if item.Type == "" {
			item.Type = "text"
		}
		if item.Type != "text" && item.Type != "image" && item.Type != "video" && item.Type != "audio" && item.Type != "document" {
			return nil, fmt.Errorf("tipo de conteúdo inválido: %s", item.Type)
		}
		if item.Type == "text" {
			if item.Content == "" {
				continue
			}
			item.MediaURL = ""
			item.MediaBase64 = ""
			item.MediaFileName = ""
			normalized = append(normalized, item)
			continue
		}
		if item.MediaBase64 != "" {
			ext := services.GetExtensionFromBase64(item.MediaBase64)
			if ext == "" {
				ext = services.GetExtensionFromType(item.Type)
			}
			if item.MediaFileName != "" {
				if dotIdx := strings.LastIndex(item.MediaFileName, "."); dotIdx != -1 {
					ext = item.MediaFileName[dotIdx:]
				}
			}
			savedFileName, err := services.SaveBase64File(item.MediaBase64, ext)
			if err != nil {
				return nil, fmt.Errorf("erro ao salvar arquivo da campanha")
			}
			if err := scanSavedUpload(savedFileName, clamAVAddr); err != nil {
				return nil, fmt.Errorf("mídia bloqueada pela verificação de segurança")
			}
			item.MediaURL = "/uploads/" + savedFileName
		}
		if item.MediaURL == "" && !allowExistingMedia {
			return nil, fmt.Errorf("adicione o arquivo para %s", campaignItemTypeLabel(item.Type))
		}
		if item.MediaURL == "" {
			continue
		}
		item.MediaBase64 = ""
		normalized = append(normalized, item)
	}
	if len(normalized) == 0 {
		return nil, fmt.Errorf("adicione pelo menos um texto ou arquivo para enviar")
	}
	return normalized, nil
}

func campaignItemTypeLabel(itemType string) string {
	switch itemType {
	case "image":
		return "imagem"
	case "video":
		return "vídeo"
	case "audio":
		return "áudio"
	case "document":
		return "documento"
	default:
		return "texto"
	}
}

func campaignPrimaryFields(items []campaignMessageItem) (string, string, string) {
	if len(items) == 0 {
		return "", "text", ""
	}
	first := items[0]
	return first.Content, first.Type, first.MediaURL
}

func campaignItemsFromStored(raw json.RawMessage, legacyContent, legacyType, legacyMediaURL string) []campaignMessageItem {
	var items []campaignMessageItem
	if len(raw) > 0 && string(raw) != "null" {
		_ = json.Unmarshal(raw, &items)
	}
	if len(items) == 0 {
		if legacyType == "" {
			legacyType = "text"
		}
		items = []campaignMessageItem{{Type: legacyType, Content: legacyContent, MediaURL: legacyMediaURL}}
	}
	return items
}

func nullableTimeValue(value sql.NullTime) interface{} {
	if !value.Valid {
		return nil
	}
	return value.Time
}

func nullableInt64Value(value sql.NullInt64) interface{} {
	if !value.Valid {
		return nil
	}
	return value.Int64
}

func CreateCampaign(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)

		var body struct {
			Name             string                `json:"name"`
			ChannelID        string                `json:"channel_id"`
			MessageContent   string                `json:"message_content"`
			MessageType      string                `json:"message_type"`
			MediaURL         string                `json:"media_url"`
			MediaBase64      string                `json:"media_base64"`
			MediaFileName    string                `json:"media_filename"`
			ContentItems     []campaignMessageItem `json:"content_items"`
			ScheduledAt      string                `json:"scheduled_at"`
			Timezone         string                `json:"timezone"`
			FrequencyCapDays int                   `json:"frequency_cap_days"`
			TotalContacts    int                   `json:"total_contacts"`
			// Left out means everyone; sent empty means nobody was chosen.
			FilterTag  *string   `json:"filter_tag"`
			ContactIDs *[]string `json:"contact_ids"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}
		if strings.TrimSpace(body.Name) == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Nome da campanha é obrigatório"})
		}
		filterTag, contactIDs := "", []string{}
		if body.FilterTag != nil {
			if filterTag = strings.TrimSpace(*body.FilterTag); filterTag == "" {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Selecione a tag que vai receber a campanha"})
			}
		}
		if body.ContactIDs != nil {
			if contactIDs = *body.ContactIDs; len(contactIDs) == 0 {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Selecione pelo menos um contato"})
			}
		}
		if body.MessageType == "" {
			body.MessageType = "text"
		}
		contentItems, err := normalizeCampaignItems(body.ContentItems, body.MessageContent, body.MessageType, body.MediaURL, body.MediaBase64, body.MediaFileName, false, svc.Config.ClamAVAddr)
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}
		body.MessageContent, body.MessageType, body.MediaURL = campaignPrimaryFields(contentItems)
		contentItemsJSON, _ := json.Marshal(contentItems)
		if body.Timezone == "" {
			body.Timezone = "America/Sao_Paulo"
		}
		var scheduledAt interface{}
		if strings.TrimSpace(body.ScheduledAt) != "" {
			parsed, parseErr := time.Parse(time.RFC3339, body.ScheduledAt)
			if parseErr != nil || parsed.Before(time.Now()) {
				return c.Status(400).JSON(fiber.Map{"error": "Data de agendamento inválida"})
			}
			scheduledAt = parsed.UTC()
		}

		id := uuid.New().String()
		tx, err := svc.DB.Begin()
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		defer tx.Rollback()

		// Stored unchecked, this id was later joined to the WhatsApp instance
		// when sending, so a campaign could go out through another tenant's
		// connected number.
		if body.ChannelID != "" && !belongsToCompany(svc.DB, "channels", body.ChannelID, companyID) {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Canal inválido"})
		}

		_, err = tx.Exec(`
			INSERT INTO campaigns
				(id, company_id, channel_id, name, message_content, message_type, media_url,
				 variables, total_contacts, created_by, scheduled_at, timezone,
				 frequency_cap_days, approval_status, status)
			VALUES ($1, $2, NULLIF($3, '')::uuid, $4, $5, $6, NULLIF($7, ''),
				$8::jsonb, $9, $10, $11, $12, $13, 'draft', 'draft')
		`, id, companyID, body.ChannelID, body.Name, body.MessageContent, body.MessageType,
			body.MediaURL, string(contentItemsJSON), body.TotalContacts,
			userID, scheduledAt, body.Timezone, body.FrequencyCapDays)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		totalContacts, err := createCampaignRecipients(tx, id, companyID, filterTag, contactIDs)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		_, err = tx.Exec("UPDATE campaigns SET total_contacts = $1 WHERE id = $2 AND company_id = $3", totalContacts, id, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		if err := tx.Commit(); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id})
	}
}

func UpdateCampaign(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		campaignID := c.Params("id")

		var body struct {
			Name             string                `json:"name"`
			MessageContent   string                `json:"message_content"`
			MessageType      string                `json:"message_type"`
			MediaURL         string                `json:"media_url"`
			MediaBase64      string                `json:"media_base64"`
			MediaFileName    string                `json:"media_filename"`
			ContentItems     []campaignMessageItem `json:"content_items"`
			FrequencyCapDays int                   `json:"frequency_cap_days"`
			// Absent keeps the current date; "" removes the schedule.
			ScheduledAt *string `json:"scheduled_at"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}
		if strings.TrimSpace(body.Name) == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Nome da campanha é obrigatório"})
		}
		contentItems, err := normalizeCampaignItems(body.ContentItems, body.MessageContent, body.MessageType, body.MediaURL, body.MediaBase64, body.MediaFileName, true, svc.Config.ClamAVAddr)
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}
		body.MessageContent, body.MessageType, body.MediaURL = campaignPrimaryFields(contentItems)
		contentItemsJSON, _ := json.Marshal(contentItems)

		var scheduledAt interface{}
		if body.ScheduledAt != nil && strings.TrimSpace(*body.ScheduledAt) != "" {
			parsed, parseErr := time.Parse(time.RFC3339, *body.ScheduledAt)
			if parseErr != nil || parsed.Before(time.Now()) {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Data de agendamento inválida"})
			}
			scheduledAt = parsed.UTC()
		}

		res, err := svc.DB.Exec(`
			UPDATE campaigns
			SET name = $1, message_content = $2, message_type = $3, media_url = NULLIF($4, ''),
				variables = $5::jsonb, frequency_cap_days = $6,
				scheduled_at = CASE WHEN $9 THEN $10::timestamp ELSE scheduled_at END,
				approval_status = 'draft', approved_by = NULL, approved_at = NULL, updated_at = NOW()
			WHERE id = $7 AND company_id = $8 AND status IN ('draft', 'paused')
		`, body.Name, body.MessageContent, body.MessageType, body.MediaURL, string(contentItemsJSON), body.FrequencyCapDays, campaignID, companyID, body.ScheduledAt != nil, scheduledAt)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		affected, _ := res.RowsAffected()
		if affected == 0 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Só é possível editar campanhas em rascunho ou pausadas"})
		}

		return c.JSON(fiber.Map{"message": "Campaign updated"})
	}
}

// rowsAffected is nil-safe: a failed Exec returns no result at all.
func rowsAffected(result sql.Result) int64 {
	if result == nil {
		return 0
	}
	affected, _ := result.RowsAffected()
	return affected
}

func DeleteCampaign(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		campaignID := c.Params("id")

		res, err := svc.DB.Exec("DELETE FROM campaigns WHERE id = $1 AND company_id = $2", campaignID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		affected, _ := res.RowsAffected()
		if affected == 0 {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Campanha não encontrada"})
		}
		return c.JSON(fiber.Map{"message": "Campaign deleted"})
	}
}

func StartCampaign(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		campaignID := c.Params("id")
		var approvalStatus string
		if err := svc.DB.QueryRow(`SELECT approval_status FROM campaigns WHERE id = $1 AND company_id = $2`,
			campaignID, companyID).Scan(&approvalStatus); err != nil {
			return c.Status(404).JSON(fiber.Map{"error": "Campanha não encontrada"})
		}
		if approvalStatus != "approved" {
			return c.Status(400).JSON(fiber.Map{"error": "A campanha precisa ser aprovada antes do envio"})
		}

		instanceName, err := prepareCampaignForSending(svc.DB, campaignID, companyID)
		if err != nil {
			if strings.Contains(err.Error(), "sem destinatários pendentes") {
				return c.JSON(fiber.Map{"message": "Campaign completed", "status": "completed"})
			}
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}

		_, err = svc.DB.Exec("UPDATE campaigns SET status = 'sending', started_at = COALESCE(started_at, NOW()), updated_at = NOW() WHERE id = $1 AND company_id = $2",
			campaignID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		jobID, err := svc.Jobs.Enqueue(companyID, "campaign.send", campaignID, fiber.Map{
			"campaign_id": campaignID, "company_id": companyID, "instance_name": instanceName,
		}, time.Now())
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível enfileirar a campanha"})
		}
		return c.JSON(fiber.Map{"message": "Campaign queued", "job_id": jobID})
	}
}

func ApproveCampaign(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		result, err := svc.DB.Exec(`
			UPDATE campaigns SET approval_status = 'approved', approved_by = $3,
				approved_at = NOW(), updated_at = NOW()
			WHERE id = $1 AND company_id = $2 AND status IN ('draft', 'paused', 'scheduled')
		`, c.Params("id"), c.Locals("company_id"), c.Locals("user_id"))
		if err != nil || rowsAffected(result) == 0 {
			return c.Status(400).JSON(fiber.Map{"error": "Campanha não encontrada ou não pode ser aprovada"})
		}
		logAuditEvent(svc.DB, c, "campaign.approve", "campaign", c.Params("id"), nil)
		return c.JSON(fiber.Map{"message": "Campanha aprovada"})
	}
}

func ScheduleCampaign(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var body struct {
			ScheduledAt string `json:"scheduled_at"`
			Timezone    string `json:"timezone"`
		}
		if c.BodyParser(&body) != nil {
			return c.Status(400).JSON(fiber.Map{"error": "Dados inválidos"})
		}
		when, err := time.Parse(time.RFC3339, body.ScheduledAt)
		if err != nil || when.Before(time.Now()) {
			return c.Status(400).JSON(fiber.Map{"error": "Informe uma data futura válida"})
		}
		if body.Timezone == "" {
			body.Timezone = "America/Sao_Paulo"
		}
		companyID := c.Locals("company_id").(string)
		campaignID := c.Params("id")
		var approved string
		_ = svc.DB.QueryRow(`SELECT approval_status FROM campaigns WHERE id = $1 AND company_id = $2`,
			campaignID, companyID).Scan(&approved)
		if approved != "approved" {
			return c.Status(400).JSON(fiber.Map{"error": "Aprove a campanha antes de agendar"})
		}
		instanceName, err := prepareCampaignForSending(svc.DB, campaignID, companyID)
		if err != nil {
			return c.Status(400).JSON(fiber.Map{"error": err.Error()})
		}
		_, err = svc.DB.Exec(`UPDATE campaigns SET status = 'scheduled', scheduled_at = $3,
			timezone = $4, updated_at = NOW() WHERE id = $1 AND company_id = $2`,
			campaignID, companyID, when.UTC(), body.Timezone)
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao agendar campanha"})
		}
		jobID, err := svc.Jobs.Enqueue(companyID, "campaign.send", campaignID, fiber.Map{
			"campaign_id": campaignID, "company_id": companyID, "instance_name": instanceName,
		}, when)
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Erro ao criar agendamento"})
		}
		return c.JSON(fiber.Map{"message": "Campanha agendada", "job_id": jobID})
	}
}

func RegisterDurableJobHandlers(svc *services.Container) {
	svc.Jobs.Register("campaign.send", func(ctx context.Context, raw json.RawMessage) error {
		var payload struct {
			CampaignID   string `json:"campaign_id"`
			CompanyID    string `json:"company_id"`
			InstanceName string `json:"instance_name"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return err
		}
		if payload.CampaignID == "" || payload.CompanyID == "" || payload.InstanceName == "" {
			return fmt.Errorf("payload de campanha incompleto")
		}
		result, err := svc.DB.Exec(`
			UPDATE campaigns SET status = 'sending', started_at = COALESCE(started_at, NOW()), updated_at = NOW()
			WHERE id = $1 AND company_id = $2 AND status IN ('sending', 'scheduled')
		`, payload.CampaignID, payload.CompanyID)
		if err != nil {
			return err
		}
		affected, _ := result.RowsAffected()
		if affected == 0 {
			return nil
		}
		return runCampaignSender(ctx, svc, payload.CampaignID, payload.CompanyID, payload.InstanceName)
	})
	svc.Jobs.Register("campaign.email.send", func(ctx context.Context, raw json.RawMessage) error {
		var payload emailCampaignJobPayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return err
		}
		if payload.JobKey == "" || payload.CompanyID == "" || payload.ChannelID == "" || payload.Recipient.ID == "" {
			return fmt.Errorf("payload de e-mail incompleto")
		}
		var allowed bool
		err := svc.DB.QueryRowContext(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM contacts contact
				WHERE contact.id = $1 AND contact.company_id = $2
				  AND LOWER(TRIM(contact.email)) = LOWER(TRIM($3))
				  AND COALESCE(contact.is_opted_out, false) = false
				  AND COALESCE(contact.is_blocked, false) = false
				  AND NOT EXISTS (
					SELECT 1 FROM campaign_suppressions suppression
					WHERE suppression.company_id = contact.company_id AND suppression.channel = 'email'
					  AND LOWER(TRIM(suppression.destination)) = LOWER(TRIM(contact.email))
				  )
				  AND NOT EXISTS (
					SELECT 1 FROM contact_channel_consents consent
					WHERE consent.contact_id = contact.id AND consent.channel IN ('email', 'marketing')
					  AND consent.purpose = 'marketing'
					  AND consent.status IN ('revoked', 'denied', 'opted_out')
				  )
			)
		`, payload.Recipient.ID, payload.CompanyID, payload.Recipient.Email).Scan(&allowed)
		if err != nil {
			return err
		}
		if !allowed {
			return nil
		}
		var alreadySent bool
		if err := svc.DB.QueryRowContext(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM messages
				WHERE company_id = $1 AND metadata ->> 'bulk_job_id' = $2
			)
		`, payload.CompanyID, payload.JobKey).Scan(&alreadySent); err != nil {
			return err
		}
		if alreadySent {
			return nil
		}
		externalID, err := svc.Email.SendMarketingEmail(payload.CompanyID, payload.ChannelID,
			payload.Recipient.Email, payload.Subject, payload.Content)
		if err != nil {
			return err
		}
		if err := recordEmailCampaignMessage(svc.DB, payload.CompanyID, payload.ChannelID,
			payload.UserID, payload.Recipient, payload.Subject, payload.Content, externalID, payload.JobKey); err != nil {
			return err
		}
		providerID := externalID
		if providerID == "" {
			providerID = payload.JobKey
		}
		_, _ = svc.DB.ExecContext(ctx, `
			INSERT INTO campaign_delivery_events
				(id, company_id, contact_id, channel, destination, event_type, provider_event_id)
			VALUES ($1, $2, $3, 'email', $4, 'sent', $5)
			ON CONFLICT (company_id, provider_event_id, event_type) DO NOTHING
		`, uuid.New().String(), payload.CompanyID, payload.Recipient.ID, payload.Recipient.Email, providerID)
		return nil
	})
}

func ResumeDurableCampaigns(svc *services.Container) error {
	rows, err := svc.DB.Query(`
		SELECT c.id, c.company_id, wi.instance_name, c.scheduled_at
		FROM campaigns c
		JOIN channels ch ON ch.id = c.channel_id
		JOIN whatsapp_instances wi ON wi.channel_id = ch.id
		WHERE c.status IN ('sending', 'scheduled')
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var campaignID, companyID, instanceName string
		var scheduledAt sql.NullTime
		if rows.Scan(&campaignID, &companyID, &instanceName, &scheduledAt) != nil {
			continue
		}
		availableAt := time.Now()
		if scheduledAt.Valid && scheduledAt.Time.After(availableAt) {
			availableAt = scheduledAt.Time
		}
		_, _ = svc.Jobs.Enqueue(companyID, "campaign.send", campaignID, fiber.Map{
			"campaign_id": campaignID, "company_id": companyID, "instance_name": instanceName,
		}, availableAt)
	}
	return rows.Err()
}

func createCampaignRecipients(tx *sql.Tx, campaignID, companyID, filterTag string, contactIDs []string) (int, error) {
	var res sql.Result
	var err error
	if len(contactIDs) > 0 {
		res, err = tx.Exec(`
			INSERT INTO campaign_contacts (campaign_id, contact_id)
			SELECT $1, c.id
			FROM contacts c
			WHERE c.company_id = $2
			  AND c.phone IS NOT NULL
			  AND COALESCE(c.is_opted_out, false) = false
			  AND COALESCE(c.is_blocked, false) = false
			  AND NOT EXISTS (
				SELECT 1 FROM campaign_suppressions suppression
				WHERE suppression.company_id = c.company_id AND suppression.channel = 'whatsapp'
				  AND `+services.PhoneKeySQL("suppression.destination")+` = `+services.PhoneKeySQL("c.phone")+`
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM contact_channel_consents consent
				WHERE consent.contact_id = c.id AND consent.channel IN ('whatsapp', 'marketing')
				  AND consent.purpose = 'marketing' AND consent.status IN ('revoked', 'denied', 'opted_out')
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM campaign_contacts previous
				JOIN campaigns previous_campaign ON previous_campaign.id = previous.campaign_id
				WHERE previous.contact_id = c.id AND previous.status IN ('sent', 'delivered', 'read', 'replied')
				  AND previous.sent_at >= NOW() - (
					COALESCE((SELECT frequency_cap_days FROM campaigns WHERE id = $1), 0) * INTERVAL '1 day'
				  )
				  AND COALESCE((SELECT frequency_cap_days FROM campaigns WHERE id = $1), 0) > 0
			  )
			  AND c.id = ANY($3::uuid[])
		`, campaignID, companyID, "{"+strings.Join(contactIDs, ",")+"}")
	} else if strings.TrimSpace(filterTag) != "" {
		res, err = tx.Exec(`
			INSERT INTO campaign_contacts (campaign_id, contact_id)
			SELECT $1, c.id
			FROM contacts c
			JOIN contact_tags ct ON ct.contact_id = c.id
			WHERE c.company_id = $2
			  AND c.phone IS NOT NULL
			  AND COALESCE(c.is_opted_out, false) = false
			  AND COALESCE(c.is_blocked, false) = false
			  AND NOT EXISTS (SELECT 1 FROM campaign_suppressions s WHERE s.company_id = c.company_id AND s.channel = 'whatsapp' AND `+services.PhoneKeySQL("s.destination")+` = `+services.PhoneKeySQL("c.phone")+`)
			  AND NOT EXISTS (SELECT 1 FROM contact_channel_consents consent WHERE consent.contact_id = c.id AND consent.channel IN ('whatsapp', 'marketing') AND consent.purpose = 'marketing' AND consent.status IN ('revoked', 'denied', 'opted_out'))
			  AND NOT EXISTS (
				SELECT 1 FROM campaign_contacts previous JOIN campaigns pc ON pc.id = previous.campaign_id
				WHERE previous.contact_id = c.id AND previous.status IN ('sent', 'delivered', 'read', 'replied')
				  AND previous.sent_at >= NOW() - (COALESCE((SELECT frequency_cap_days FROM campaigns WHERE id = $1), 0) * INTERVAL '1 day')
				  AND COALESCE((SELECT frequency_cap_days FROM campaigns WHERE id = $1), 0) > 0
			  )
			  AND ct.tag_id = $3::uuid
		`, campaignID, companyID, filterTag)
	} else {
		res, err = tx.Exec(`
			INSERT INTO campaign_contacts (campaign_id, contact_id)
			SELECT $1, c.id
			FROM contacts c
			WHERE c.company_id = $2
			  AND c.phone IS NOT NULL
			  AND COALESCE(c.is_opted_out, false) = false
			  AND COALESCE(c.is_blocked, false) = false
			  AND NOT EXISTS (SELECT 1 FROM campaign_suppressions s WHERE s.company_id = c.company_id AND s.channel = 'whatsapp' AND `+services.PhoneKeySQL("s.destination")+` = `+services.PhoneKeySQL("c.phone")+`)
			  AND NOT EXISTS (SELECT 1 FROM contact_channel_consents consent WHERE consent.contact_id = c.id AND consent.channel IN ('whatsapp', 'marketing') AND consent.purpose = 'marketing' AND consent.status IN ('revoked', 'denied', 'opted_out'))
			  AND NOT EXISTS (
				SELECT 1 FROM campaign_contacts previous JOIN campaigns pc ON pc.id = previous.campaign_id
				WHERE previous.contact_id = c.id AND previous.status IN ('sent', 'delivered', 'read', 'replied')
				  AND previous.sent_at >= NOW() - (COALESCE((SELECT frequency_cap_days FROM campaigns WHERE id = $1), 0) * INTERVAL '1 day')
				  AND COALESCE((SELECT frequency_cap_days FROM campaigns WHERE id = $1), 0) > 0
			  )
		`, campaignID, companyID)
	}
	if err != nil {
		return 0, err
	}
	count, _ := res.RowsAffected()
	return int(count), nil
}

func prepareCampaignForSending(db *sql.DB, campaignID, companyID string) (string, error) {
	var channelID sql.NullString
	var instanceName sql.NullString
	err := db.QueryRow(`
		SELECT c.channel_id, wi.instance_name
		FROM campaigns c
		LEFT JOIN whatsapp_instances wi ON wi.channel_id = c.channel_id
		WHERE c.id = $1 AND c.company_id = $2
	`, campaignID, companyID).Scan(&channelID, &instanceName)
	if err != nil {
		return "", fmt.Errorf("campanha não encontrada")
	}

	if !channelID.Valid || !instanceName.Valid || instanceName.String == "" {
		err = db.QueryRow(`
			SELECT ch.id, wi.instance_name
			FROM channels ch
			JOIN whatsapp_instances wi ON wi.channel_id = ch.id
			WHERE ch.company_id = $1
			  AND ch.type = 'whatsapp'
			  AND ch.status = 'connected'
			  AND wi.status = 'connected'
			ORDER BY ch.created_at DESC
			LIMIT 1
		`, companyID).Scan(&channelID, &instanceName)
		if err != nil {
			return "", fmt.Errorf("nenhum WhatsApp conectado encontrado para enviar a campanha")
		}
		_, _ = db.Exec("UPDATE campaigns SET channel_id = $1, updated_at = NOW() WHERE id = $2 AND company_id = $3", channelID.String, campaignID, companyID)
	}

	var pending int
	db.QueryRow(`
		SELECT COUNT(*)
		FROM campaign_contacts cc
		JOIN contacts c ON c.id = cc.contact_id
		WHERE cc.campaign_id = $1
		  AND c.company_id = $2
		  AND cc.status = 'pending'
	`, campaignID, companyID).Scan(&pending)
	if pending == 0 {
		_, _ = db.Exec(`
			UPDATE campaigns
			SET status = 'completed', completed_at = COALESCE(completed_at, NOW()), updated_at = NOW()
			WHERE id = $1 AND company_id = $2
		`, campaignID, companyID)
		return "", fmt.Errorf("campanha sem destinatários pendentes")
	}
	return instanceName.String, nil
}

func runCampaignSender(ctx context.Context, svc *services.Container, campaignID, companyID, instanceName string) error {
	var message, messageType string
	var mediaURL sql.NullString
	var variables []byte
	if err := svc.DB.QueryRow(`
		SELECT COALESCE(message_content, ''), COALESCE(message_type, 'text'), media_url, COALESCE(variables, '[]'::jsonb)
		FROM campaigns
		WHERE id = $1 AND company_id = $2
	`, campaignID, companyID).Scan(&message, &messageType, &mediaURL, &variables); err != nil {
		log.Printf("[CAMPAIGN] failed to load campaign %s: %v", campaignID, err)
		return err
	}
	items := campaignItemsFromStored(json.RawMessage(variables), message, messageType, mediaURL.String)

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var status string
		if err := svc.DB.QueryRowContext(ctx, "SELECT status FROM campaigns WHERE id = $1 AND company_id = $2", campaignID, companyID).Scan(&status); err != nil {
			return err
		}
		if status != "sending" {
			return nil
		}
		if services.CompanySuspended(svc.DB, companyID) {
			// Back to the queue, which holds it until the company returns.
			return errors.New("empresa suspensa")
		}
		_, _ = svc.DB.ExecContext(ctx, `
			UPDATE campaign_contacts cc SET status = 'failed', locked_at = NULL,
				error_message = CASE WHEN NULLIF(TRIM(c.phone), '') IS NULL THEN 'Contato sem telefone'
					ELSE 'Contato bloqueado, sem consentimento ou em lista de supressão' END
			FROM contacts c
			WHERE cc.campaign_id = $1 AND cc.contact_id = c.id AND cc.status = 'pending'
			  AND (
				COALESCE(c.is_opted_out, false) OR COALESCE(c.is_blocked, false)
				-- Never picked for sending, so it kept the campaign waiting forever.
				OR NULLIF(TRIM(c.phone), '') IS NULL
				OR EXISTS (
					SELECT 1 FROM campaign_suppressions s
					WHERE s.company_id = c.company_id AND s.channel = 'whatsapp'
					  AND `+services.PhoneKeySQL("s.destination")+` = `+services.PhoneKeySQL("c.phone")+`
				)
				OR EXISTS (
					SELECT 1 FROM contact_channel_consents consent
					WHERE consent.contact_id = c.id AND consent.channel IN ('whatsapp', 'marketing')
					  AND consent.purpose = 'marketing'
					  AND consent.status IN ('revoked', 'denied', 'opted_out')
				)
			  )
		`, campaignID)

		var campaignContactID, contactID, name, phone, email, companyName string
		err := svc.DB.QueryRowContext(ctx, `
			SELECT cc.id, c.id, COALESCE(c.name, ''), c.phone, COALESCE(c.email, ''), COALESCE(c.company_name, '')
			FROM campaign_contacts cc
			JOIN contacts c ON c.id = cc.contact_id
			WHERE cc.campaign_id = $1
			  AND c.company_id = $2
			  AND cc.status = 'pending'
			  AND COALESCE(cc.next_attempt_at, NOW()) <= NOW()
			  AND c.phone IS NOT NULL
			  AND COALESCE(c.is_opted_out, false) = false
			  AND COALESCE(c.is_blocked, false) = false
			ORDER BY cc.id
			LIMIT 1
		`, campaignID, companyID).Scan(&campaignContactID, &contactID, &name, &phone, &email, &companyName)
		if err == sql.ErrNoRows {
			if campaignHasPendingRetry(svc.DB, campaignID) {
				if !waitForCampaign(ctx, campaignMessageDelay) {
					return ctx.Err()
				}
				continue
			}
			break
		}
		if err != nil {
			log.Printf("[CAMPAIGN] failed to load next recipient for %s: %v", campaignID, err)
			return err
		}

		// Sending with WhatsApp down spends every recipient's attempts.
		var instanceStatus string
		err = svc.DB.QueryRowContext(ctx, `
			SELECT instance_name, COALESCE(status, '') FROM whatsapp_instances
			WHERE company_id = $1 AND (instance_name = $2 OR channel_id = (SELECT channel_id FROM campaigns WHERE id = $3))
			ORDER BY (instance_name = $2) DESC LIMIT 1
		`, companyID, instanceName, campaignID).Scan(&instanceName, &instanceStatus)
		if err == sql.ErrNoRows {
			// It was removed and will never reconnect. Paused, the campaign can
			// be resumed through another WhatsApp by whoever looks after it.
			log.Printf("[CAMPAIGN] %s paused: WhatsApp instance %s no longer exists", campaignID, instanceName)
			_, err = svc.DB.ExecContext(ctx, "UPDATE campaigns SET status = 'paused', updated_at = NOW() WHERE id = $1 AND status = 'sending'", campaignID)
			return err
		}
		if err != nil {
			return err
		}
		if instanceStatus != "connected" {
			log.Printf("[CAMPAIGN] %s is waiting for WhatsApp instance %s to reconnect", campaignID, instanceName)
			if !waitForCampaign(ctx, campaignReconnectDelay) {
				return ctx.Err()
			}
			continue
		}
		_, _ = svc.DB.ExecContext(ctx, "UPDATE campaign_contacts SET locked_at = NOW(), last_attempt_at = NOW() WHERE id = $1", campaignContactID)
		err = sendCampaignItems(svc, campaignID, campaignContactID, instanceName, phone, items, name, phone, email, companyName)
		if err != nil {
			requeueCampaignContact(svc.DB, campaignContactID, err)
		} else {
			// This row is what takes the recipient out of the pending set.
			// Ignoring a failure here left them pending, so the very next
			// iteration selected them again and kept re-sending in a loop.
			if _, dbErr := svc.DB.ExecContext(ctx, `
				UPDATE campaign_contacts
				SET status = CASE WHEN status IN ('delivered', 'read', 'replied') THEN status ELSE 'sent' END,
					sent_at = COALESCE(sent_at, NOW()),
					locked_at = NULL,
					error_message = NULL
				WHERE id = $1
			`, campaignContactID); dbErr != nil {
				log.Printf("[CAMPAIGN] failed to mark recipient %s as sent, stopping %s to avoid resending: %v", campaignContactID, campaignID, dbErr)
				return dbErr
			}
		}
		refreshCampaignCounters(svc.DB, campaignID)
		if !waitForCampaign(ctx, campaignMessageDelay) {
			return ctx.Err()
		}
	}

	finalizeCampaignIfDone(svc.DB, campaignID)
	return nil
}

func waitForCampaign(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func campaignHasPendingRetry(db *sql.DB, campaignID string) bool {
	var pending int
	_ = db.QueryRow(`
		SELECT COUNT(*)
		FROM campaign_contacts
		WHERE campaign_id = $1
		  AND status = 'pending'
	`, campaignID).Scan(&pending)
	return pending > 0
}

func requeueCampaignContact(db *sql.DB, campaignContactID string, sendErr error) {
	var retryCount int
	_ = db.QueryRow("SELECT COALESCE(retry_count, 0) FROM campaign_contacts WHERE id = $1", campaignContactID).Scan(&retryCount)
	retryCount++
	if retryCount >= 4 {
		_, _ = db.Exec(`
			UPDATE campaign_contacts
			SET status = 'failed', retry_count = $1, locked_at = NULL, error_message = $2
			WHERE id = $3
		`, retryCount, sendErr.Error(), campaignContactID)
		return
	}

	delayMinutes := 1
	if retryCount == 2 {
		delayMinutes = 5
	} else if retryCount >= 3 {
		delayMinutes = 15
	}
	_, _ = db.Exec(`
		UPDATE campaign_contacts
		SET status = 'pending',
			retry_count = $1,
			next_attempt_at = NOW() + ($2 || ' minutes')::interval,
			locked_at = NULL,
			error_message = $3
		WHERE id = $4
	`, retryCount, delayMinutes, sendErr.Error(), campaignContactID)
}

// campaignItemAlreadySent reports whether this recipient already received
// this item of a multi-message campaign, so a retry resumes instead of
// starting over.
func campaignItemAlreadySent(db *sql.DB, campaignContactID string, itemIndex int) bool {
	var exists bool
	if err := db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM campaign_contact_messages
			WHERE campaign_contact_id = $1 AND item_index = $2
		)
	`, campaignContactID, itemIndex).Scan(&exists); err != nil {
		return false
	}
	return exists
}

func sendCampaignItems(svc *services.Container, campaignID, campaignContactID, instanceName, phone string, items []campaignMessageItem, name, contactPhone, email, companyName string) error {
	for index, item := range items {
		// A retry restarts this loop at the first item, so without this a
		// failure on item 3 of 4 re-sent items 1 and 2 to a customer who
		// already had them, once per retry.
		if campaignItemAlreadySent(svc.DB, campaignContactID, index) {
			continue
		}

		text := renderCampaignMessage(item.Content, name, contactPhone, email, companyName)
		var externalID string
		var err error
		switch item.Type {
		case "audio":
			externalID, err = svc.Evolution.SendAudioMessage(instanceName, phone, publicCampaignMediaURL(svc, item.MediaURL))
		case "image", "video", "document":
			if item.Type == "document" && item.MediaFileName == "" {
				item.MediaFileName = "Documento" + filepath.Ext(item.MediaURL)
			}
			externalID, err = svc.Evolution.SendMediaMessage(instanceName, phone, item.Type, publicCampaignMediaURL(svc, item.MediaURL), text, item.MediaFileName)
		default:
			externalID, err = svc.Evolution.SendTextMessage(instanceName, phone, text)
		}
		if err != nil {
			return fmt.Errorf("%s %d: %w", campaignItemTypeLabel(item.Type), index+1, err)
		}
		// Record the delivery even when the provider answers without a
		// message id: the row is what stops a retry from sending this item
		// again, and a synthetic id keeps that working. It is prefixed so it
		// can never collide with a real WhatsApp id used for status updates.
		if externalID == "" {
			externalID = fmt.Sprintf("local:%s:%d", campaignContactID, index)
		}
		if _, dbErr := svc.DB.Exec(`
			INSERT INTO campaign_contact_messages (id, campaign_id, campaign_contact_id, external_id, message_type, item_index, status, content, media_url, media_filename)
			VALUES ($1, $2, $3, $4, $5, $6, 'sent', $7, NULLIF($8, ''), NULLIF($9, ''))
			ON CONFLICT (external_id) DO UPDATE SET
				status = EXCLUDED.status,
				updated_at = NOW()
		`, uuid.New().String(), campaignID, campaignContactID, externalID, item.Type, index, text, item.MediaURL, item.MediaFileName); dbErr != nil {
			log.Printf("[CAMPAIGN] failed to record item %d for recipient %s: %v", index, campaignContactID, dbErr)
		}
		svc.Evolution.ShowCampaignMessages(campaignContactID)
		if index < len(items)-1 {
			time.Sleep(time.Second)
		}
	}
	return nil
}

func publicCampaignMediaURL(svc *services.Container, mediaURL string) string {
	if strings.HasPrefix(mediaURL, "http://") || strings.HasPrefix(mediaURL, "https://") {
		return mediaURL
	}
	baseURL := publicBaseURL(svc.Config.EvolutionWebhookURL)
	if strings.HasPrefix(mediaURL, "/uploads/") {
		return signedUploadURL(baseURL, filepath.Base(mediaURL), svc.Config.JWTSecret, time.Now().Add(10*time.Minute))
	}
	return strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(mediaURL, "/")
}

func finalizeCampaignIfDone(db *sql.DB, campaignID string) {
	refreshCampaignCounters(db, campaignID)
	var remaining int
	_ = db.QueryRow(`
		SELECT COUNT(*)
		FROM campaign_contacts cc
		JOIN contacts c ON c.id = cc.contact_id
		WHERE cc.campaign_id = $1
		  AND cc.status = 'pending'
		  AND c.phone IS NOT NULL
		  AND COALESCE(c.is_opted_out, false) = false
	`, campaignID).Scan(&remaining)
	if remaining == 0 {
		_, _ = db.Exec("UPDATE campaigns SET status = 'completed', completed_at = COALESCE(completed_at, NOW()), updated_at = NOW() WHERE id = $1 AND status = 'sending'", campaignID)
	}
}

func refreshCampaignCounters(db *sql.DB, campaignID string) {
	_, _ = db.Exec(`
		UPDATE campaigns c
		SET total_contacts = stats.total_contacts,
			sent_count = stats.sent_count,
			delivered_count = stats.delivered_count,
			read_count = stats.read_count,
			replied_count = stats.replied_count,
			failed_count = stats.failed_count,
			updated_at = NOW()
		FROM (
			SELECT campaign_id,
				   COUNT(*)::int AS total_contacts,
				   COUNT(*) FILTER (WHERE status IN ('sent', 'delivered', 'read', 'replied'))::int AS sent_count,
				   COUNT(*) FILTER (WHERE status IN ('delivered', 'read', 'replied'))::int AS delivered_count,
				   COUNT(*) FILTER (WHERE status IN ('read', 'replied'))::int AS read_count,
				   COUNT(*) FILTER (WHERE status = 'replied')::int AS replied_count,
				   COUNT(*) FILTER (WHERE status = 'failed')::int AS failed_count
			FROM campaign_contacts
			WHERE campaign_id = $1
			GROUP BY campaign_id
		) stats
		WHERE c.id = stats.campaign_id
	`, campaignID)
}

func renderCampaignMessage(template, name, phone, email, companyName string) string {
	replacer := strings.NewReplacer(
		"{{nome}}", name,
		"{{telefone}}", phone,
		"{{email}}", email,
		"{{empresa}}", companyName,
	)
	return replacer.Replace(template)
}

type emailCampaignRecipient struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Phone       string `json:"phone"`
	Email       string `json:"email"`
	CompanyName string `json:"company_name"`
}

type emailCampaignJobPayload struct {
	JobKey    string                 `json:"job_key"`
	CompanyID string                 `json:"company_id"`
	UserID    string                 `json:"user_id"`
	ChannelID string                 `json:"channel_id"`
	Subject   string                 `json:"subject"`
	Content   string                 `json:"content"`
	Recipient emailCampaignRecipient `json:"recipient"`
}

func SendEmailCampaign(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)

		var body struct {
			ChannelID  string   `json:"channel_id"`
			Subject    string   `json:"subject"`
			Content    string   `json:"content"`
			SendToAll  bool     `json:"send_to_all"`
			ContactIDs []string `json:"contact_ids"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}
		body.ChannelID = strings.TrimSpace(body.ChannelID)
		body.Subject = strings.TrimSpace(body.Subject)
		body.Content = strings.TrimSpace(body.Content)
		if body.ChannelID == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Selecione a caixa de entrada de envio"})
		}
		if !belongsToCompany(svc.DB, "channels", body.ChannelID, companyID) {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Caixa de entrada inválida"})
		}
		var isEmail bool
		_ = svc.DB.QueryRow("SELECT type = 'email' FROM channels WHERE id = $1", body.ChannelID).Scan(&isEmail)
		if !isEmail {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Escolha uma caixa de entrada de e-mail"})
		}
		if body.Subject == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Assunto é obrigatório"})
		}
		if body.Content == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Mensagem é obrigatória"})
		}
		if !body.SendToAll && len(body.ContactIDs) == 0 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Selecione pelo menos um contato"})
		}
		// WhatsApp campaigns wait for an administrator's approval; an e-mail
		// to the whole base has none, so only an administrator sends it.
		if role, _ := c.Locals("role_slug").(string); body.SendToAll && role != "admin" && role != "super-admin" {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "Só um administrador pode enviar e-mail para todos os contatos. Selecione os contatos manualmente."})
		}
		if !body.SendToAll {
			for _, contactID := range body.ContactIDs {
				if _, err := uuid.Parse(contactID); err != nil {
					return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Contato selecionado inválido"})
				}
			}
		}

		recipients, err := loadEmailCampaignRecipients(svc.DB, companyID, body.SendToAll, body.ContactIDs)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		if len(recipients) == 0 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Nenhum contato com e-mail válido encontrado"})
		}

		batchID := uuid.New().String()
		failures := make([]fiber.Map, 0)
		queuedCount := 0
		queueStartedAt := time.Now()
		for recipientIndex, recipient := range recipients {
			subject := renderCampaignMessage(body.Subject, recipient.Name, recipient.Phone, recipient.Email, recipient.CompanyName)
			content := renderCampaignMessage(body.Content, recipient.Name, recipient.Phone, recipient.Email, recipient.CompanyName)
			content += "\n\n--\nNão deseja mais receber estes e-mails? Cancele a inscrição: " + unsubscribeURL(svc, companyID, recipient.ID)
			jobKey := batchID + ":" + recipient.ID
			_, err := svc.Jobs.Enqueue(companyID, "campaign.email.send", jobKey, emailCampaignJobPayload{
				JobKey: jobKey, CompanyID: companyID, UserID: userID, ChannelID: body.ChannelID,
				Subject: subject, Content: content, Recipient: recipient,
			}, queueStartedAt.Add(time.Duration(recipientIndex)*campaignMessageDelay))
			if err != nil {
				failures = append(failures, fiber.Map{
					"contact_id": recipient.ID,
					"name":       recipient.Name,
					"email":      recipient.Email,
					"error":      err.Error(),
				})
				continue
			}
			queuedCount++
		}
		logAuditEvent(svc.DB, c, "campaign.email.queue", "campaign", "", fiber.Map{
			"batch_id": batchID, "total": len(recipients), "queued_count": queuedCount,
			"failed_count": len(failures), "channel_id": body.ChannelID,
		})

		return c.JSON(fiber.Map{
			"total":        len(recipients),
			"queued_count": queuedCount,
			"sent_count":   0,
			"failed_count": len(failures),
			"failures":     failures,
		})
	}
}

func loadEmailCampaignRecipients(db *sql.DB, companyID string, sendToAll bool, contactIDs []string) ([]emailCampaignRecipient, error) {
	args := []interface{}{companyID}
	filter := ""
	if !sendToAll {
		filter = "AND c.id = ANY($2::uuid[])"
		args = append(args, "{"+strings.Join(contactIDs, ",")+"}")
	}
	rows, err := db.Query(fmt.Sprintf(`
		SELECT c.id, COALESCE(NULLIF(c.name, ''), c.email), COALESCE(c.phone, ''), c.email, COALESCE(c.company_name, '')
		FROM contacts c
		WHERE c.company_id = $1
		  AND NULLIF(TRIM(c.email), '') IS NOT NULL
		  AND COALESCE(c.is_opted_out, false) = false
		  AND COALESCE(c.is_blocked, false) = false
		  AND NOT EXISTS (
			SELECT 1 FROM campaign_suppressions suppression
			WHERE suppression.company_id = c.company_id
			  AND suppression.channel = 'email'
			  AND LOWER(TRIM(suppression.destination)) = LOWER(TRIM(c.email))
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM contact_channel_consents consent
			WHERE consent.contact_id = c.id
			  AND consent.channel IN ('email', 'marketing')
			  AND consent.purpose = 'marketing'
			  AND consent.status IN ('revoked', 'denied', 'opted_out')
		  )
		  %s
		ORDER BY LOWER(COALESCE(NULLIF(c.name, ''), c.email)), c.email
	`, filter), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	recipients := []emailCampaignRecipient{}
	for rows.Next() {
		var recipient emailCampaignRecipient
		if err := rows.Scan(&recipient.ID, &recipient.Name, &recipient.Phone, &recipient.Email, &recipient.CompanyName); err != nil {
			return nil, err
		}
		recipient.Email = strings.TrimSpace(recipient.Email)
		if recipient.Email != "" {
			recipients = append(recipients, recipient)
		}
	}
	return recipients, rows.Err()
}

func recordEmailCampaignMessage(db *sql.DB, companyID, channelID, userID string, recipient emailCampaignRecipient, subject, content, externalID, bulkJobID string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var conversationID string
	err = tx.QueryRow(`
		SELECT id
		FROM conversations
		WHERE company_id = $1 AND contact_id = $2 AND channel_id = $3
		ORDER BY COALESCE(last_message_at, created_at) DESC
		LIMIT 1
	`, companyID, recipient.ID, channelID).Scan(&conversationID)
	if err == sql.ErrNoRows {
		// Kept out of the queue until the person answers, which reopens it.
		// Without resolved_at it does not count as a finished attendance.
		conversationID = uuid.New().String()
		_, err = tx.Exec(`
			INSERT INTO conversations (id, company_id, contact_id, channel_id, status, subject, last_message_at, last_message_preview)
			VALUES ($1, $2, $3, $4, 'resolved', $5, NOW(), $6)
		`, conversationID, companyID, recipient.ID, channelID, subject, content)
	}
	if err != nil {
		return err
	}

	metadata, _ := json.Marshal(fiber.Map{"source": "email_campaign", "subject": subject, "bulk_job_id": bulkJobID})
	_, err = tx.Exec(`
		INSERT INTO messages (id, conversation_id, company_id, sender_type, sender_id, content, message_type, external_id, status, metadata, created_at)
		VALUES ($1, $2, $3, 'user', NULLIF($4, '')::uuid, $5, 'email', NULLIF($6, ''), 'sent', $7::jsonb, NOW())
	`, uuid.New().String(), conversationID, companyID, userID, content, externalID, metadata)
	if err != nil {
		return err
	}

	_, err = tx.Exec(`
		UPDATE conversations
		SET subject = COALESCE(NULLIF(subject, ''), $1),
			last_message_at = NOW(),
			last_message_preview = $2,
			updated_at = NOW()
		WHERE id = $3 AND company_id = $4
	`, subject, services.MessagePreview(content, "text"), conversationID, companyID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func PauseCampaign(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		campaignID := c.Params("id")

		result, err := svc.DB.Exec("UPDATE campaigns SET status = 'paused', updated_at = NOW() WHERE id = $1 AND company_id = $2 AND status IN ('sending', 'scheduled')",
			campaignID, companyID)
		if err != nil {
			log.Printf("[CAMPAIGNS] failed to pause campaign %s: %v", campaignID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to pause campaign"})
		}
		if rowsAffected(result) == 0 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Só é possível pausar campanhas em envio ou agendadas"})
		}

		return c.JSON(fiber.Map{"message": "Campaign paused"})
	}
}

// ============================================
// METRICS
// ============================================

func GetMetrics(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		assignedTo := c.Query("assigned_to")

		var totalConversations, openConversations, resolvedConversations int
		var totalMessages int
		var dealsWonValue, dealsOpenValue float64
		var dealsWonCount int
		var totalContacts int
		var slaWithin, slaBreached int

		conversationFilter := "company_id = $1"
		conversationArgs := []interface{}{companyID}
		if assignedTo != "" {
			conversationFilter += ` AND (
				assigned_to = $2
				OR EXISTS (
					SELECT 1 FROM messages m
					WHERE m.conversation_id = conversations.id
					  AND m.company_id = conversations.company_id
					  AND m.sender_type = 'user'
					  AND m.sender_id = $2
					  AND COALESCE(m.is_private, false) = false
				)
			)`
			conversationArgs = append(conversationArgs, assignedTo)
		}

		// Conversations metrics
		svc.DB.QueryRow("SELECT COUNT(*) FROM conversations WHERE "+conversationFilter, conversationArgs...).Scan(&totalConversations)
		svc.DB.QueryRow("SELECT COUNT(*) FROM conversations WHERE "+conversationFilter+" AND status IN ('open', 'in_progress', 'pending')", conversationArgs...).Scan(&openConversations)
		svc.DB.QueryRow("SELECT COUNT(*) FROM conversations WHERE "+conversationFilter+" AND status = 'resolved' AND resolved_at IS NOT NULL", conversationArgs...).Scan(&resolvedConversations)

		// Messages
		if assignedTo != "" {
			svc.DB.QueryRow(`
				SELECT COUNT(*) FROM messages
				WHERE company_id = $1
				  AND sender_type = 'user'
				  AND sender_id = $2
				  AND COALESCE(is_private, false) = false
			`, companyID, assignedTo).Scan(&totalMessages)
		} else {
			svc.DB.QueryRow("SELECT COUNT(*) FROM messages WHERE company_id = $1", companyID).Scan(&totalMessages)
		}

		// Deals
		dealFilter := "company_id = $1"
		dealArgs := []interface{}{companyID}
		if assignedTo != "" {
			dealFilter += " AND assigned_to = $2"
			dealArgs = append(dealArgs, assignedTo)
		}
		svc.DB.QueryRow("SELECT COALESCE(SUM(value), 0) FROM deals WHERE "+dealFilter+" AND status = 'won'", dealArgs...).Scan(&dealsWonValue)
		svc.DB.QueryRow("SELECT COALESCE(SUM(value), 0) FROM deals WHERE "+dealFilter+" AND status = 'open'", dealArgs...).Scan(&dealsOpenValue)
		svc.DB.QueryRow("SELECT COUNT(*) FROM deals WHERE "+dealFilter+" AND status = 'won'", dealArgs...).Scan(&dealsWonCount)

		// Contacts
		if assignedTo != "" {
			svc.DB.QueryRow("SELECT COUNT(*) FROM contacts WHERE company_id = $1 AND assigned_to = $2", companyID, assignedTo).Scan(&totalContacts)
		} else {
			svc.DB.QueryRow("SELECT COUNT(*) FROM contacts WHERE company_id = $1", companyID).Scan(&totalContacts)
		}

		svc.DB.QueryRow(`
			SELECT COUNT(*) FROM conversations
			WHERE `+conversationFilter+` AND customer_company_id IS NOT NULL AND status = 'resolved'
			  AND (
			    (first_response_due_at IS NULL OR (first_response_at IS NOT NULL AND first_response_at <= first_response_due_at))
			    AND (resolution_due_at IS NULL OR (resolved_at IS NOT NULL AND resolved_at <= resolution_due_at))
			  )
		`, conversationArgs...).Scan(&slaWithin)
		svc.DB.QueryRow(`
			SELECT COUNT(*) FROM conversations
			WHERE `+conversationFilter+` AND customer_company_id IS NOT NULL
			  AND (
			    (first_response_due_at IS NOT NULL AND COALESCE(first_response_at, NOW()) > first_response_due_at)
			    OR (resolution_due_at IS NOT NULL AND COALESCE(resolved_at, NOW()) > resolution_due_at)
			  )
		`, conversationArgs...).Scan(&slaBreached)

		metrics := fiber.Map{
			"total_conversations":    totalConversations,
			"open_conversations":     openConversations,
			"resolved_conversations": resolvedConversations,
			"total_messages":         totalMessages,
			"deals_won_value":        dealsWonValue,
			"deals_open_value":       dealsOpenValue,
			"deals_won_count":        dealsWonCount,
			"total_contacts":         totalContacts,
			"sla_within":             slaWithin,
			"sla_breached":           slaBreached,
		}

		return c.JSON(fiber.Map{"metrics": metrics})
	}
}

func GetAttendanceMetrics(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		assignedTo := c.Query("assigned_to")

		var attended, resolved int
		var totalTimeMinutes, avgTimeMinutes float64

		// Base filter. For a selected attendant, keep historical attribution by
		// considering conversations where the attendant sent a public message.
		baseFilter := "c.company_id = $1"
		args := []interface{}{companyID}
		argIdx := 2

		if assignedTo != "" {
			baseFilter += fmt.Sprintf(` AND (
				c.assigned_to = $%d
				OR EXISTS (
					SELECT 1 FROM messages m
					WHERE m.conversation_id = c.id
					  AND m.company_id = c.company_id
					  AND m.sender_type = 'user'
					  AND m.sender_id = $%d
					  AND COALESCE(m.is_private, false) = false
				)
			)`, argIdx, argIdx)
			args = append(args, assignedTo)
			argIdx++
		}

		// Attended = conversations assigned to an attendant or handled by an attendant message.
		queryAttended := fmt.Sprintf(`
			SELECT COUNT(*) FROM conversations c
			WHERE %s
			  AND (
			    c.assigned_to IS NOT NULL
			    OR EXISTS (
			      SELECT 1 FROM messages m
			      WHERE m.conversation_id = c.id
			        AND m.company_id = c.company_id
			        AND m.sender_type = 'user'
			        AND COALESCE(m.is_private, false) = false
			    )
			  )
		`, baseFilter)
		svc.DB.QueryRow(queryAttended, args...).Scan(&attended)

		// Resolved
		queryResolved := fmt.Sprintf("SELECT COUNT(*) FROM conversations c WHERE %s AND c.status = 'resolved' AND c.resolved_at IS NOT NULL", baseFilter)
		svc.DB.QueryRow(queryResolved, args...).Scan(&resolved)

		// Average time of attendance (from created_at to resolved_at)
		queryAvg := fmt.Sprintf(`
			SELECT COALESCE(EXTRACT(EPOCH FROM AVG(c.resolved_at - c.created_at))/60, 0),
			       COALESCE(EXTRACT(EPOCH FROM SUM(c.resolved_at - c.created_at))/60, 0)
			FROM conversations c WHERE %s AND c.status = 'resolved' AND c.resolved_at IS NOT NULL
		`, baseFilter)
		svc.DB.QueryRow(queryAvg, args...).Scan(&avgTimeMinutes, &totalTimeMinutes)

		return c.JSON(fiber.Map{
			"attended":           attended,
			"resolved":           resolved,
			"total_time_minutes": totalTimeMinutes,
			"avg_time_minutes":   avgTimeMinutes,
		})
	}
}

// ============================================
// ANNOUNCEMENTS
// ============================================

func GetAnnouncements(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)

		rows, _ := svc.DB.Query(`
			SELECT ia.id, ia.title, ia.content, ia.priority, ia.is_pinned, ia.published_at,
				   COALESCE(u.name, '') as author_name,
				   EXISTS(SELECT 1 FROM announcement_reads ar WHERE ar.announcement_id = ia.id AND ar.user_id = $2) as is_read
			FROM internal_announcements ia
			LEFT JOIN users u ON ia.author_id = u.id
			WHERE ia.company_id = $1 AND (ia.expires_at IS NULL OR ia.expires_at > NOW())
			ORDER BY ia.is_pinned DESC, ia.published_at DESC
			LIMIT 50
		`, companyID, userID)

		var announcements []map[string]interface{}
		if rows != nil {
			defer rows.Close()
			for rows.Next() {
				var id, title, content, priority, authorName string
				var isPinned, isRead bool
				var publishedAt string
				rows.Scan(&id, &title, &content, &priority, &isPinned, &publishedAt, &authorName, &isRead)
				announcements = append(announcements, map[string]interface{}{
					"id": id, "title": title, "content": content, "priority": priority,
					"is_pinned": isPinned, "published_at": publishedAt, "author_name": authorName, "is_read": isRead,
				})
			}
		}

		return c.JSON(fiber.Map{"announcements": announcements})
	}
}

func CreateAnnouncement(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)

		var body struct {
			Title    string `json:"title"`
			Content  string `json:"content"`
			Priority string `json:"priority"`
			IsPinned bool   `json:"is_pinned"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Dados inválidos"})
		}
		body.Title, body.Content = strings.TrimSpace(body.Title), strings.TrimSpace(body.Content)
		if body.Title == "" || body.Content == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o título e a mensagem"})
		}
		if len([]rune(body.Title)) > 500 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "O título deve ter no máximo 500 caracteres"})
		}

		if body.Priority == "" {
			body.Priority = "normal"
		}

		id := uuid.New().String()
		if _, err := svc.DB.Exec(`
			INSERT INTO internal_announcements (id, company_id, author_id, title, content, priority, is_pinned)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
		`, id, companyID, userID, body.Title, body.Content, body.Priority, body.IsPinned); err != nil {
			log.Printf("[ANNOUNCEMENTS] failed to create announcement: %v", err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to create announcement"})
		}

		return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id})
	}
}

func DeleteAnnouncement(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		result, err := svc.DB.Exec("DELETE FROM internal_announcements WHERE id = $1 AND company_id = $2", c.Params("id"), c.Locals("company_id"))
		if err != nil {
			log.Printf("[ANNOUNCEMENTS] failed to delete announcement: %v", err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível excluir o comunicado"})
		}
		if affected, _ := result.RowsAffected(); affected == 0 {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Comunicado não encontrado"})
		}
		return c.JSON(fiber.Map{"message": "Comunicado excluído"})
	}
}

func MarkAnnouncementRead(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		userID := c.Locals("user_id").(string)
		announcementID := c.Params("id")

		if _, err := svc.DB.Exec(`
			INSERT INTO announcement_reads (announcement_id, user_id)
			SELECT id, $2 FROM internal_announcements WHERE id = $1 AND company_id = $3
			ON CONFLICT DO NOTHING
		`, announcementID, userID, c.Locals("company_id")); err != nil {
			log.Printf("[ANNOUNCEMENTS] failed to mark announcement %s read for user %s: %v", announcementID, userID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to mark as read"})
		}

		return c.JSON(fiber.Map{"message": "Marked as read"})
	}
}

// ============================================
// WIDGETS
// ============================================

func GetWidgets(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)

		rows, _ := svc.DB.Query(`
			SELECT id, name, primary_color, greeting_message, position, is_active, created_at
			FROM widgets WHERE company_id = $1 ORDER BY created_at, id
		`, companyID)

		var widgets []map[string]interface{}
		if rows != nil {
			defer rows.Close()
			for rows.Next() {
				var id, name, color, greeting, position string
				var isActive bool
				var createdAt string
				rows.Scan(&id, &name, &color, &greeting, &position, &isActive, &createdAt)
				widgets = append(widgets, map[string]interface{}{
					"id": id, "name": name, "primary_color": color,
					"greeting_message": greeting, "position": position,
					"is_active": isActive, "created_at": createdAt,
				})
			}
		}

		return c.JSON(fiber.Map{"widgets": widgets})
	}
}

func CreateWidget(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)

		var body struct {
			Name            string `json:"name"`
			PrimaryColor    string `json:"primary_color"`
			GreetingMessage string `json:"greeting_message"`
			Position        string `json:"position"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}

		if body.PrimaryColor == "" {
			body.PrimaryColor = "#3B82F6"
		}
		if body.Position == "" {
			body.Position = "bottom-right"
		}
		if body.GreetingMessage == "" {
			body.GreetingMessage = "Olá! Como podemos ajudar?"
		}

		id := uuid.New().String()
		if _, err := svc.DB.Exec(`
			INSERT INTO widgets (id, company_id, name, primary_color, greeting_message, position)
			VALUES ($1, $2, $3, $4, $5, $6)
		`, id, companyID, body.Name, body.PrimaryColor, body.GreetingMessage, body.Position); err != nil {
			log.Printf("[WIDGETS] failed to create widget: %v", err)
			return storageError(c, err, "Não foi possível criar o widget")
		}

		return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id})
	}
}

func UpdateWidget(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		widgetID := c.Params("id")

		var body struct {
			Name            string `json:"name"`
			PrimaryColor    string `json:"primary_color"`
			GreetingMessage string `json:"greeting_message"`
			Position        string `json:"position"`
			IsActive        bool   `json:"is_active"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}

		result, err := svc.DB.Exec(`
			UPDATE widgets SET name = $1, primary_color = $2, greeting_message = $3, position = $4, is_active = $5, updated_at = NOW()
			WHERE id = $6 AND company_id = $7
		`, body.Name, body.PrimaryColor, body.GreetingMessage, body.Position, body.IsActive, widgetID, companyID)
		if err != nil {
			log.Printf("[WIDGETS] failed to update widget %s: %v", widgetID, err)
			return storageError(c, err, "Não foi possível salvar o widget")
		}
		if updated, _ := result.RowsAffected(); updated == 0 {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Widget não encontrado"})
		}

		return c.JSON(fiber.Map{"message": "Widget updated"})
	}
}

func GetWidgetPublicConfig(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		widgetID := c.Params("id")

		var companyID, name, color, greeting, position string
		var channelsDisplayed json.RawMessage
		err := svc.DB.QueryRow(`
			SELECT company_id, name, primary_color, greeting_message, position, channels_displayed
			FROM widgets WHERE id = $1 AND is_active = true
		`, widgetID).Scan(&companyID, &name, &color, &greeting, &position, &channelsDisplayed)
		if err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Widget not found"})
		}

		return c.JSON(fiber.Map{
			"id": widgetID, "company_id": companyID, "name": name, "primary_color": color, "greeting_message": greeting,
			"position": position, "channels_displayed": channelsDisplayed,
		})
	}
}

func SendWidgetMessage(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		widgetID := c.Params("id")
		var body struct {
			VisitorID string `json:"visitor_id"`
			Name      string `json:"name"`
			Email     string `json:"email"`
			Phone     string `json:"phone"`
			Message   string `json:"message"`
			PageURL   string `json:"page_url"`
			// Optional attachment picked by the visitor.
			MediaBase64 string `json:"media_base64"`
			FileName    string `json:"file_name"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}
		body.Message = strings.TrimSpace(body.Message)
		hasFile := body.MediaBase64 != ""
		if hasFile && body.Message == "" {
			body.Message = filepath.Base(strings.TrimSpace(body.FileName))
		}
		if body.Message == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Mensagem é obrigatória"})
		}
		if utf8.RuneCountInString(body.Message) > widgetMessageLimit {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": fmt.Sprintf("A mensagem pode ter no máximo %d caracteres. Divida o texto em partes.", widgetMessageLimit)})
		}
		if body.VisitorID == "" {
			body.VisitorID = uuid.New().String()
		}
		// Anyone on the internet reaches this route; an address that is not
		// an e-mail would only make every campaign to it fail later.
		body.Email = widgetEmail(body.Email)
		visitor := widgetVisitorKey(c.IP(), svc.Config.JWTSecret)

		var companyID string
		err := svc.DB.QueryRow("SELECT company_id FROM widgets WHERE id = $1 AND is_active = true", widgetID).Scan(&companyID)
		if err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Widget not found"})
		}

		// Authenticate an existing visitor before looking up or updating their
		// contact. visitor_id is client-controlled and must not by itself grant
		// permission to overwrite stored contact information.
		sessionToken := c.Get("X-Widget-Session")
		if svc.Auth.HasActiveWidgetSession(widgetID, body.VisitorID) &&
			!svc.Auth.ValidateActiveWidgetSession(widgetID, body.VisitorID, sessionToken) {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "Sessão do widget inválida ou expirada"})
		}

		// An open conversation is only continued by the browser that holds its
		// session token. Matching it by contact let anyone who typed somebody
		// else's e-mail or phone read that person's whole conversation.
		conversationID := svc.Auth.OpenWidgetConversation(widgetID, body.VisitorID, sessionToken, companyID)
		var blocked bool
		if err := svc.DB.QueryRow(`
			SELECT EXISTS (
				SELECT 1 FROM contacts co
				WHERE co.company_id = $1 AND co.is_blocked
				  AND (co.custom_fields->>'visitor_id' = $2 OR co.id = (SELECT contact_id FROM conversations WHERE id = NULLIF($3, '')::uuid))
			)
		`, companyID, body.VisitorID, conversationID).Scan(&blocked); err != nil {
			log.Printf("[WIDGET] failed to check visitor of widget %s: %v", widgetID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Tente novamente em instantes"})
		}
		if blocked {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "Este chat não está disponível para você"})
		}
		if tooMany, err := widgetFlooding(svc.DB, companyID, conversationID, visitor); err != nil {
			log.Printf("[WIDGET] failed to count visitor activity of widget %s: %v", widgetID, err)
		} else if tooMany {
			c.Set("Retry-After", "60")
			return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{"error": "Muitas mensagens em pouco tempo. Aguarde um minuto e tente de novo."})
		}

		messageType := "text"
		var mediaURL, mediaFileName string
		if hasFile {
			savedName, fileType, fileErr := saveWidgetUpload(body.MediaBase64, body.FileName, svc.Config.ClamAVAddr)
			if fileErr != nil {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": fileErr.Error()})
			}
			messageType = fileType
			mediaURL = "/uploads/" + savedName
			mediaFileName = filepath.Base(strings.TrimSpace(body.FileName))
		}

		channelID, err := ensureWebchatChannel(svc.DB, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		contactID, err := getOrCreateWidgetContact(svc.DB, companyID, body.VisitorID, body.Name, body.Email, body.Phone)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		if conversationID == "" {
			conversationID, err = createWidgetConversation(svc.DB, companyID, channelID, contactID, body.PageURL, visitor)
			if err == nil {
				noteWidgetKnownContact(svc.DB, companyID, conversationID, contactID, body.Email, body.Phone)
			}
		}
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		messageID := uuid.New().String()
		_, err = svc.DB.Exec(`
			INSERT INTO messages (id, conversation_id, company_id, sender_type, sender_id, content, message_type, media_url, media_filename, status)
			VALUES ($1, $2, $3, 'contact', $4, $5, $6, NULLIF($7, ''), NULLIF($8, ''), 'delivered')
		`, messageID, conversationID, companyID, contactID, body.Message, messageType, mediaURL, mediaFileName)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		_, _ = svc.DB.Exec(`
			UPDATE conversations
			SET last_message_at = NOW(), last_message_preview = $1, unread_count = unread_count + 1, updated_at = NOW()
			WHERE id = $2
		`, services.MessagePreview(body.Message, messageType), conversationID)

		event := fiber.Map{
			"id": messageID, "conversation_id": conversationID, "sender_type": "contact",
			"sender_id": contactID, "content": body.Message, "message_type": messageType,
			"status": "delivered", "created_at": time.Now(),
		}
		if mediaURL != "" {
			event["media_url"] = signedMediaPath(messageID, companyID, svc.Config.JWTSecret, time.Now().Add(widgetMediaLinkTTL))
			event["media_filename"] = mediaFileName
		}
		svc.WSHub.BroadcastToCompany(companyID, "new_message", event)

		// Broadcast to widget visitor WebSocket room so they get agent replies in real-time
		svc.WSHub.BroadcastToRoom("widget:"+conversationID, "new_message", fiber.Map{
			"id": messageID, "conversation_id": conversationID, "sender_type": "contact",
			"content": body.Message, "message_type": messageType, "created_at": time.Now(),
		})

		// Trigger bot automation (same as WhatsApp incoming messages)
		safe.Go("bot-trigger", func() { svc.Bot.TriggerBot(companyID, conversationID, contactID, channelID, body.Message, "", "") })

		if !svc.Auth.ValidateWidgetSession(widgetID, conversationID, body.VisitorID, sessionToken) {
			sessionToken, err = svc.Auth.CreateWidgetSession(widgetID, conversationID, body.VisitorID)
			if err != nil {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível criar a sessão segura"})
			}
		}
		return c.JSON(fiber.Map{
			"conversation_id": conversationID, "visitor_id": body.VisitorID,
			"message_id": messageID, "session_token": sessionToken,
		})
	}
}

func CloseWidgetConversation(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		widgetID := c.Params("id")
		var body struct {
			ConversationID string `json:"conversation_id"`
			VisitorID      string `json:"visitor_id"`
		}
		if err := c.BodyParser(&body); err != nil || body.ConversationID == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "conversation_id required"})
		}
		if !svc.Auth.ValidateWidgetSession(widgetID, body.ConversationID, body.VisitorID, c.Get("X-Widget-Session")) {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "Sessão do widget inválida ou expirada"})
		}

		var companyID string
		if err := svc.DB.QueryRow("SELECT company_id FROM widgets WHERE id = $1 AND is_active = true", widgetID).Scan(&companyID); err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Widget not found"})
		}

		// Verify the conversation belongs to this company
		var exists bool
		svc.DB.QueryRow("SELECT EXISTS(SELECT 1 FROM conversations WHERE id = $1 AND company_id = $2)", body.ConversationID, companyID).Scan(&exists)
		if !exists {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Conversation not found"})
		}

		if err := svc.Message.CloseConversation(body.ConversationID, companyID); err != nil && !errors.Is(err, services.ErrAlreadyResolved) {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		_ = svc.Auth.RevokeWidgetSession(widgetID, body.ConversationID, body.VisitorID)

		// Notify other widget connections and the CRM
		svc.WSHub.BroadcastToRoom("widget:"+body.ConversationID, "conversation_closed", map[string]interface{}{
			"conversation_id": body.ConversationID,
		})

		return c.JSON(fiber.Map{"message": "Conversation closed"})
	}
}

func GetWidgetMessages(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		widgetID := c.Params("id")
		conversationID := c.Query("conversation_id")
		if conversationID == "" {
			return c.JSON(fiber.Map{"messages": []fiber.Map{}})
		}
		visitorID := c.Query("visitor_id")
		if !svc.Auth.ValidateWidgetSession(widgetID, conversationID, visitorID, c.Get("X-Widget-Session")) {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "Sessão do widget inválida ou expirada"})
		}
		var companyID string
		err := svc.DB.QueryRow("SELECT company_id FROM widgets WHERE id = $1 AND is_active = true", widgetID).Scan(&companyID)
		if err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Widget not found"})
		}
		rows, err := svc.DB.Query(`
			SELECT * FROM (
				SELECT m.id, m.sender_type, COALESCE(m.content, ''), m.message_type, m.created_at,
				       COALESCE(u.name, COALESCE(m.metadata->>'bot_name', '')),
				       COALESCE(u.avatar_url, ''), COALESCE(m.media_url, '')
				FROM messages m
				LEFT JOIN users u ON m.sender_type = 'user' AND m.sender_id = u.id
				WHERE m.conversation_id = $1 AND m.company_id = $2 AND COALESCE(m.is_private, false) = false
				ORDER BY m.created_at DESC
				LIMIT 100
			) recent
			ORDER BY created_at ASC
		`, conversationID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		defer rows.Close()
		messages := []fiber.Map{}
		for rows.Next() {
			var id, senderType, content, msgType, senderName, senderAvatar, mediaURL string
			var createdAt time.Time
			if err := rows.Scan(&id, &senderType, &content, &msgType, &createdAt, &senderName, &senderAvatar, &mediaURL); err == nil {
				if strings.HasPrefix(mediaURL, "/uploads/") {
					mediaURL = signedMediaPath(id, companyID, svc.Config.JWTSecret, time.Now().Add(widgetMediaLinkTTL))
				}
				messages = append(messages, fiber.Map{
					"id": id, "sender_type": senderType, "content": content,
					"message_type": msgType, "created_at": createdAt,
					"sender_name": senderName, "sender_avatar": senderAvatar,
					"media_url": mediaURL,
				})
			}
		}

		// Check conversation status so the widget can detect closure via polling
		var convStatus string
		svc.DB.QueryRow("SELECT COALESCE(status, 'open') FROM conversations WHERE id = $1 AND company_id = $2", conversationID, companyID).Scan(&convStatus)

		return c.JSON(fiber.Map{"messages": messages, "status": convStatus})
	}
}

func ensureWebchatChannel(db *sql.DB, companyID string) (string, error) {
	var channelID string
	err := db.QueryRow("SELECT id FROM channels WHERE company_id = $1 AND type = 'webchat' AND is_active = true ORDER BY created_at LIMIT 1", companyID).Scan(&channelID)
	if err == nil {
		return channelID, nil
	}
	channelID = uuid.New().String()
	_, err = db.Exec(`
		INSERT INTO channels (id, company_id, name, type, status, is_active)
		VALUES ($1, $2, 'Widget do site', 'webchat', 'connected', true)
	`, channelID, companyID)
	return channelID, err
}

// getOrCreateWidgetContact resolves the visitor's contact. Only the visitor id
// kept by that browser identifies somebody: an e-mail or phone typed into a
// public form proves nothing, so it never attaches the visitor to (nor edits)
// a customer that already exists. The attendant can merge the two afterwards.
func getOrCreateWidgetContact(db *sql.DB, companyID, visitorID, name, email, phone string) (string, error) {
	var contactID string
	phone = strings.TrimSpace(phone)
	email = strings.TrimSpace(email)
	name = strings.TrimSpace(name)

	// A phone is unique per company; one that belongs to another contact is
	// kept as informational data only.
	// The rest is stored the way WhatsApp identifies people, so the visitor
	// doesn't become a second contact when they write from there.
	informedPhone := phone
	phone = services.NormalizeEvolutionPhone(phone)
	if len(phone) < 12 {
		phone = ""
	}
	if owner, exists := services.FindContactIDByPhone(db, companyID, phone); exists {
		var sameVisitor bool
		if err := db.QueryRow("SELECT COALESCE(custom_fields->>'visitor_id', '') = $2 FROM contacts WHERE id = $1", owner, visitorID).Scan(&sameVisitor); err != nil {
			return "", err
		}
		if !sameVisitor {
			phone = ""
		}
	}

	err := db.QueryRow(
		"SELECT id FROM contacts WHERE company_id = $1 AND custom_fields->>'visitor_id' = $2 LIMIT 1",
		companyID, visitorID,
	).Scan(&contactID)
	if err == nil {
		if _, err := db.Exec("UPDATE contacts SET name = COALESCE(NULLIF($1, ''), name), email = COALESCE(NULLIF($2, ''), email), phone = COALESCE(NULLIF($3, ''), phone), updated_at = NOW() WHERE id = $4", name, email, phone, contactID); err != nil {
			log.Printf("[WIDGET] failed to update contact %s: %v", contactID, err)
		}
		return contactID, nil
	}
	if err != sql.ErrNoRows {
		return "", err
	}

	contactID = uuid.New().String()
	if name == "" {
		name = "Visitante do site"
	}
	fields := fiber.Map{"visitor_id": visitorID}
	if informedPhone != "" {
		fields["telefone_informado"] = informedPhone
	}
	customFields, _ := json.Marshal(fields)
	_, err = db.Exec(`
		INSERT INTO contacts (id, company_id, name, phone, email, origin, custom_fields)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), 'widget', $6::jsonb)
	`, contactID, companyID, name, phone, email, string(customFields))
	return contactID, err
}

// noteWidgetKnownContact leaves the attendant an internal note when the typed
// e-mail or phone belongs to somebody already registered, since the visitor
// is not linked to that person automatically.
func noteWidgetKnownContact(db *sql.DB, companyID, conversationID, contactID, email, phone string) {
	email, phone = strings.TrimSpace(email), strings.TrimSpace(phone)
	if email == "" && phone == "" {
		return
	}
	var name string
	phoneOwner, _ := services.FindContactIDByPhone(db, companyID, phone)
	err := db.QueryRow(`
		SELECT name FROM contacts
		WHERE company_id = $1 AND id <> $2
		  AND (($3 <> '' AND LOWER(email) = LOWER($3)) OR id::text = $4)
		ORDER BY created_at LIMIT 1
	`, companyID, contactID, email, phoneOwner).Scan(&name)
	if err != nil {
		return
	}
	informed := email
	if phone != "" {
		informed = phone
	}
	note := fmt.Sprintf("O visitante informou %s, que já pertence ao contato \"%s\". A identidade não foi confirmada: confira antes de passar informações e, se for a mesma pessoa, use Mesclar em Contatos.", informed, name)
	if _, err := db.Exec(`
		INSERT INTO messages (id, conversation_id, company_id, sender_type, content, message_type, is_private, status)
		VALUES ($1, $2, $3, 'system', $4, 'text', true, 'sent')
	`, uuid.New().String(), conversationID, companyID, note); err != nil {
		log.Printf("[WIDGET] failed to save identity note: %v", err)
	}
}

// What one person writing in the site chat never reaches; a script opening a
// conversation per request filled the inbox with a thousand a minute.
const (
	widgetMessageLimit          = 4000
	widgetNewConversationsLimit = 5  // per address, every 10 minutes
	widgetMessagesPerMinute     = 30 // per conversation
)

// widgetVisitorKey tells visitors apart without storing their IP address.
func widgetVisitorKey(ip, secret string) string {
	sum := sha256.Sum256([]byte(secret + "|widget|" + ip))
	return hex.EncodeToString(sum[:12])
}

func widgetFlooding(db *sql.DB, companyID, conversationID, visitor string) (bool, error) {
	var count int
	if conversationID != "" {
		err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE conversation_id = $1 AND sender_type = 'contact'
			AND created_at > NOW() - INTERVAL '1 minute'`, conversationID).Scan(&count)
		return count >= widgetMessagesPerMinute, err
	}
	err := db.QueryRow(`SELECT COUNT(*) FROM conversations WHERE company_id = $1 AND metadata->>'visitor' = $2
		AND created_at > NOW() - INTERVAL '10 minutes'`, companyID, visitor).Scan(&count)
	return count >= widgetNewConversationsLimit, err
}

func widgetPageURL(value string) string {
	value = strings.TrimSpace(value)
	if runes := []rune(value); len(runes) > 2000 {
		value = string(runes[:2000])
	}
	return value
}

func widgetEmail(value string) string {
	email := normalizeSuppressionDestination("email", value)
	if at := strings.LastIndex(email, "@"); at < 1 || !strings.Contains(email[at:], ".") {
		return ""
	}
	return email
}

func createWidgetConversation(db *sql.DB, companyID, channelID, contactID, pageURL, visitor string) (string, error) {
	conversationID := uuid.New().String()
	metadata, _ := json.Marshal(fiber.Map{"page_url": widgetPageURL(pageURL), "visitor": visitor})
	_, err := db.Exec(`
		INSERT INTO conversations (id, company_id, contact_id, channel_id, status, priority, metadata, last_message_at)
		VALUES ($1, $2, $3, $4, 'open', 'normal', $5, NOW())
	`, conversationID, companyID, contactID, channelID, string(metadata))
	if err == nil {
		services.ApplyConversationSLA(db, companyID, conversationID)
	}
	return conversationID, err
}

const widgetUploadLimit = 10 * 1024 * 1024

// widgetUploadTypes lists what an anonymous visitor may attach, mapped to the
// message type the chat renders.
var widgetUploadTypes = map[string]string{
	".jpg": "image", ".jpeg": "image", ".png": "image", ".webp": "image", ".gif": "image",
	".mp3": "audio", ".ogg": "audio", ".m4a": "audio", ".wav": "audio",
	".mp4": "video", ".webm": "video", ".mov": "video",
	".pdf": "document", ".doc": "document", ".docx": "document", ".xls": "document", ".xlsx": "document",
	".ppt": "document", ".pptx": "document", ".txt": "document", ".csv": "document", ".zip": "document", ".xml": "document",
}

func saveWidgetUpload(base64Data, fileName, clamAVAddr string) (string, string, error) {
	extension := strings.ToLower(filepath.Ext(strings.TrimSpace(fileName)))
	fileType, allowed := widgetUploadTypes[extension]
	if !allowed {
		return "", "", fmt.Errorf("tipo de arquivo não permitido")
	}
	if len(base64Data) > widgetUploadLimit*4/3+1024 {
		return "", "", fmt.Errorf("o arquivo deve ter no máximo 10 MB")
	}
	savedName, err := services.SaveBase64File(base64Data, extension)
	if err != nil {
		log.Printf("[WIDGET] failed to save attachment: %v", err)
		return "", "", fmt.Errorf("não foi possível receber o arquivo")
	}
	if err := scanSavedUpload(savedName, clamAVAddr); err != nil {
		return "", "", fmt.Errorf("arquivo bloqueado pela verificação de segurança")
	}
	return savedName, fileType, nil
}

func GetWidgetEmbedScript(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		widgetID := c.Params("id")
		apiBase := c.Protocol() + "://" + c.Hostname()
		script := fmt.Sprintf(`(function(){
  if(window.__vgonWidgetLoaded) return; window.__vgonWidgetLoaded=true;
  var widgetId=%q, apiBase=%q;
  var wsBase=apiBase.replace(/^http/,"ws");
  var visitorId=localStorage.getItem("vgon_wv")||""; if(!visitorId){visitorId=Date.now()+"-"+Math.random().toString(16).slice(2);localStorage.setItem("vgon_wv",visitorId);}
  var conversationId=localStorage.getItem("vgon_wc")||"";
  var sessionToken=localStorage.getItem("vgon_ws")||"";
  var savedName=localStorage.getItem("vgon_wn")||"";
  var savedContact=localStorage.getItem("vgon_we")||"";
  var seen={}, ws=null, pollTimer=null, typingTimer=null, unread=0, panelOpen=false, sending=0;
  function css(el,s){for(var k in s)el.style[k]=s[k];}
  function esc(s){return String(s||"").replace(/[<>&"]/g,function(x){return{"<":"&lt;",">":"&gt;","&":"&amp;",'"':"&quot;"}[x]});}
  function iconRobot(size){
    size=size||64;
    return '<div class="vgon-robot" style="width:'+size+'px;height:'+size+'px"><div class="vgon-robot-antenna"></div><div class="vgon-robot-head"><span></span><i></i><b></b></div><div class="vgon-robot-dot"></div></div>';
  }
  function timeOf(v){var d=v?new Date(v):new Date();if(isNaN(d.getTime()))d=new Date();return String(d.getHours()).padStart(2,"0")+":"+String(d.getMinutes()).padStart(2,"0");}
  function linkify(text){
    var safe=esc(text);
    return safe.replace(/((https?:\/\/|www\.)[^\s<]+)/g,function(url){
      var href=url.indexOf("http")===0?url:"https://"+url;
      return '<a href="'+href+'" target="_blank" rel="noopener noreferrer">'+url+'</a>';
    });
  }
  function setUnread(n){
    unread=n;
    var badge=document.getElementById("vgon-unread");
    if(badge){badge.textContent=String(unread);badge.style.display=unread>0?"flex":"none";}
  }
  function setScreen(screen){
    var welcome=document.getElementById("vgon-welcome");
    var chat=document.getElementById("vgon-chat");
    if(welcome)welcome.style.display=screen==="welcome"?"flex":"none";
    if(chat)chat.style.display=screen==="chat"?"flex":"none";
    if(screen==="chat"){setTimeout(function(){var input=document.getElementById("vgon-message");if(input)input.focus();},80);}
  }
  function appendMsg(log,text,own,color,id,senderName,senderAvatar,createdAt,messageType,mediaURL){
    if(id&&seen[id])return;if(id)seen[id]=true;
    hideTyping();
    var row=document.createElement("div");
    row.className="vgon-msg-row "+(own?"vgon-own":"vgon-bot");
    var avatarSrc=senderAvatar?(senderAvatar.indexOf("http")===0?senderAvatar:apiBase+senderAvatar):"";
    var avatar=own?"":'<div class="vgon-mini-avatar">'+(avatarSrc?'<img src="'+esc(avatarSrc)+'" alt="">':iconRobot(30))+'</div>';
    var content=messageType&&messageType!=="text"&&mediaURL?'<a class="vgon-media-link" href="'+esc(mediaURL.indexOf("http")===0?mediaURL:apiBase+mediaURL)+'" target="_blank">Abrir '+esc(messageType)+'</a>':linkify(text);
    row.innerHTML=avatar+'<div><div class="vgon-bubble">'+content+'</div><div class="vgon-time">'+timeOf(createdAt)+(own?' <span>✓✓</span>':'')+'</div></div>';
    log.appendChild(row);log.scrollTop=log.scrollHeight;
    if(!own&&!panelOpen)setUnread(unread+1);
  }
  function showTyping(name){
    var el=document.getElementById("vgon-typing");if(!el)return;
    el.innerHTML='<span></span><span></span><span></span> '+esc(name||"Atendente")+" está digitando...";
    el.style.display="flex";
    clearTimeout(typingTimer);typingTimer=setTimeout(hideTyping,5000);
  }
  function hideTyping(){var el=document.getElementById("vgon-typing");if(el)el.style.display="none";}
  function handleConversationClosed(){
    conversationId="";localStorage.removeItem("vgon_wc");
    if(ws){try{ws.close();}catch(e){}}ws=null;
    var log=document.getElementById("vgon-log");
    if(log){var d=document.createElement("div");d.className="vgon-system";d.textContent="Conversa encerrada";log.appendChild(d);log.scrollTop=log.scrollHeight;}
    setScreen("welcome");
  }
  function connectWS(){
    if(!conversationId||ws&&ws.readyState<2)return;
    try{
      ws=new WebSocket(wsBase+"/ws/widget?conversation_id="+encodeURIComponent(conversationId)+"&visitor_id="+encodeURIComponent(visitorId)+"&session_token="+encodeURIComponent(sessionToken));
      ws.onmessage=function(evt){try{
        var msg=JSON.parse(evt.data);
        if(msg.event==="new_message"){
          var d=typeof msg.data==="string"?JSON.parse(msg.data):msg.data;
          if(d.sender_type!=="contact"){var log=document.getElementById("vgon-log");if(log)appendMsg(log,d.content,false,window.__vgonColor||"#4452f2",d.id,d.sender_name||"",d.sender_avatar||"",d.created_at,d.message_type,d.media_url);}
        }
        if(msg.event==="typing"){var td=typeof msg.data==="string"?JSON.parse(msg.data):msg.data;if(td.is_typing)showTyping(td.user_name||td.user_id);else hideTyping();}
        if(msg.event==="conversation_closed"){handleConversationClosed();}
      }catch(e){}};
      ws.onclose=function(){ws=null;if(conversationId)setTimeout(connectWS,4000);};
      ws.onerror=function(){};
    }catch(e){setTimeout(connectWS,4000);}
  }
  function poll(){
    // While a message is on its way its id is not known yet, and it would show twice.
    if(!conversationId||sending)return;
    var usedToken=sessionToken;
    fetch(apiBase+"/api/widget/"+widgetId+"/messages?conversation_id="+encodeURIComponent(conversationId)+"&visitor_id="+encodeURIComponent(visitorId),{headers:{"X-Widget-Session":usedToken}}).then(function(r){
      if(r.status===401&&!sending&&usedToken===sessionToken){sessionToken="";localStorage.removeItem("vgon_ws");handleConversationClosed();}
      return r.ok?r.json():{};
    }).then(function(data){
      if(sending)return;
      if(data.status==="resolved"){handleConversationClosed();return;}
      var log=document.getElementById("vgon-log");if(!log)return;
      (data.messages||[]).forEach(function(m){appendMsg(log,m.content,m.sender_type==="contact",window.__vgonColor||"#4452f2",m.id,m.sender_name||"",m.sender_avatar||"",m.created_at,m.message_type,m.media_url);});
    }).catch(function(){});
  }
  function systemNote(text){
    var log=document.getElementById("vgon-log");if(!log)return;
    var d=document.createElement("div");d.className="vgon-system";d.textContent=text;log.appendChild(d);log.scrollTop=log.scrollHeight;
  }
  function sendFile(file){
    if(file.size>10*1024*1024){systemNote("O arquivo deve ter no máximo 10 MB");return;}
    var reader=new FileReader();
    reader.onload=function(){sendMessage(file.name,String(reader.result),file.name);};
    reader.onerror=function(){systemNote("Não foi possível ler o arquivo");};
    reader.readAsDataURL(file);
  }
  function sendMessage(msg,media,fileName){
    msg=(msg||"").trim();if(!msg)return;
    var name=savedName, contact=savedContact;
    var log=document.getElementById("vgon-log");
    var tempId="t-"+Date.now();sending++;appendMsg(log,msg,true,window.__vgonColor||"#4452f2",tempId);
    fetch(apiBase+"/api/widget/"+widgetId+"/message",{method:"POST",headers:{"Content-Type":"application/json","X-Widget-Session":sessionToken},body:JSON.stringify({visitor_id:visitorId,name:name,email:contact.indexOf("@")>=0?contact:"",phone:contact.indexOf("@")>=0?"":contact,message:msg,media_base64:media||"",file_name:fileName||"",page_url:location.href})}).then(function(r){return r.json();}).then(function(data){
      sending--;
      if(data.error){systemNote("Não enviado: "+data.error);return;}
      if(data.session_token){sessionToken=data.session_token;localStorage.setItem("vgon_ws",sessionToken);}
      if(data.conversation_id){if(ws&&conversationId&&conversationId!==data.conversation_id){try{ws.close();}catch(e){}ws=null;}conversationId=data.conversation_id;localStorage.setItem("vgon_wc",conversationId);connectWS();setScreen("chat");}
      if(data.message_id)seen[data.message_id]=true;
    }).catch(function(){sending=Math.max(0,sending-1);systemNote("Mensagem não enviada. Verifique sua conexão.");});
  }
  function openPanel(){panelOpen=true;setUnread(0);var panel=document.getElementById("vgon-panel");var bubble=document.getElementById("vgon-bubble");if(panel)panel.style.display="flex";if(bubble)bubble.style.display="none";if(savedName&&savedContact||conversationId){setScreen("chat");poll();connectWS();}else{setScreen("welcome");}}
  function minimizePanel(){panelOpen=false;var panel=document.getElementById("vgon-panel");var bubble=document.getElementById("vgon-bubble");if(panel)panel.style.display="none";if(bubble)bubble.style.display="flex";}
  fetch(apiBase+"/api/widget/"+widgetId+"/config").then(function(r){return r.json();}).then(function(cfg){
    var color=cfg.primary_color||"#4452f2";window.__vgonColor=color;
    var side=cfg.position==="bottom-left"?"left":"right";
    var style=document.createElement("style");
    style.textContent='.vgon-widget *{box-sizing:border-box}.vgon-widget{font-family:Inter,system-ui,-apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif;color:#0b1238}.vgon-panel{position:fixed;bottom:22px;width:396px;max-width:calc(100vw - 24px);height:662px;max-height:calc(100vh - 28px);background:#fff;border-radius:20px;box-shadow:0 24px 70px rgba(47,52,135,.32);overflow:hidden;z-index:2147483647;display:none;flex-direction:column}.vgon-header{height:108px;background:linear-gradient(135deg,'+color+',#313bd8);color:#fff;padding:22px 22px 18px;display:flex;align-items:center;gap:14px;position:relative}.vgon-header:after{content:"";position:absolute;left:0;right:0;bottom:-1px;height:18px;background:#fff;border-radius:18px 18px 0 0}.vgon-title{font-size:16px;font-weight:800;line-height:1.1}.vgon-online{display:flex;align-items:center;gap:6px;font-size:12px;margin-top:6px}.vgon-online:before{content:"";width:8px;height:8px;background:#7ee084;border-radius:999px;display:block}.vgon-actions{margin-left:auto;display:flex;align-items:center;gap:10px;z-index:1}.vgon-icon-btn{border:0;background:transparent;color:#fff;cursor:pointer;padding:4px;line-height:1}.vgon-end-chat,.vgon-min-btn{width:34px;height:34px;border:1px solid rgba(255,255,255,.52);background:rgba(255,255,255,.14);border-radius:999px;color:#fff;font-size:20px;font-weight:800;padding:0;cursor:pointer;display:inline-flex;align-items:center;justify-content:center;line-height:1}.vgon-end-chat:hover,.vgon-min-btn:hover{background:rgba(255,255,255,.22)}.vgon-end-chat{font-size:22px}.vgon-min-btn{font-size:24px;padding-bottom:3px}.vgon-body{flex:1;display:flex;min-height:0;background:#fff}.vgon-welcome{flex:1;display:flex;flex-direction:column;align-items:center;text-align:center;padding:24px 38px 26px}.vgon-wave{width:76px;height:76px;border-radius:50%%;background:#f0f1fb;display:flex;align-items:center;justify-content:center;font-size:34px;margin-bottom:12px}.vgon-welcome h2{font-size:24px;margin:0 0 8px;font-weight:900;color:#070b36}.vgon-welcome p{margin:0 0 22px;color:#596078;line-height:1.35;font-size:15px}.vgon-field{width:100%%;text-align:left;margin-bottom:15px}.vgon-field label{display:block;font-size:12px;font-weight:800;color:#0c1238;margin-bottom:8px}.vgon-input-wrap{height:42px;border:1px solid #dde1ea;border-radius:8px;display:flex;align-items:center;gap:10px;padding:0 14px;color:#828aa2}.vgon-input-wrap input{border:0;outline:0;flex:1;font-size:14px;color:#111827;background:transparent}.vgon-start{width:100%%;height:44px;border:0;border-radius:8px;background:linear-gradient(135deg,'+color+',#3943e6);color:#fff;font-size:15px;font-weight:800;cursor:pointer;box-shadow:0 8px 18px rgba(58,65,224,.28);margin-top:8px}.vgon-secure{font-size:12px;color:#7b8399;line-height:1.35;margin-top:14px}.vgon-chat{flex:1;display:none;flex-direction:column;min-height:0}.vgon-log{flex:1;overflow-y:auto;padding:20px 24px 12px;background:#fff}.vgon-msg-row{display:flex;gap:10px;margin:0 0 16px;align-items:flex-start}.vgon-msg-row.vgon-own{justify-content:flex-end}.vgon-msg-row.vgon-own>div{max-width:74%%}.vgon-msg-row.vgon-bot>div:last-child{max-width:74%%}.vgon-bubble{padding:11px 13px;border-radius:8px;font-size:13px;line-height:1.32;white-space:pre-wrap;word-wrap:break-word;background:#f6f6f8;color:#111827;box-shadow:0 1px 0 rgba(15,23,42,.02)}.vgon-own .vgon-bubble{background:linear-gradient(135deg,'+color+',#4654f4);color:#fff;border-radius:9px}.vgon-bubble a{color:inherit;text-decoration:underline}.vgon-time{font-size:10px;color:#7c8398;margin-top:5px}.vgon-own .vgon-time{text-align:right;color:#6d7590}.vgon-mini-avatar{width:34px;height:34px;flex:0 0 34px}.vgon-mini-avatar img{width:30px;height:30px;border-radius:50%%;object-fit:cover}.vgon-typing{display:none;align-items:center;gap:4px;padding:0 24px 6px;color:#7b8399;font-size:12px}.vgon-typing span{width:5px;height:5px;background:#a8afc4;border-radius:50%%;display:inline-block;animation:vgonBlink 1s infinite}.vgon-typing span:nth-child(2){animation-delay:.15s}.vgon-typing span:nth-child(3){animation-delay:.3s}.vgon-composer{height:70px;padding:10px 24px 14px;display:flex;align-items:center;gap:8px}.vgon-compose-box{height:45px;border:1px solid #dfe3eb;border-radius:8px;display:flex;align-items:center;gap:10px;flex:1;padding:0 9px;background:#fff}.vgon-attach{border:0;background:transparent;color:#737b93;font-size:24px;cursor:pointer;line-height:1}.vgon-compose-box input{border:0;outline:0;flex:1;font-size:13px}.vgon-send{width:41px;height:35px;border:0;border-radius:8px;background:linear-gradient(135deg,'+color+',#3943e6);color:#fff;cursor:pointer;font-size:19px;display:flex;align-items:center;justify-content:center}.vgon-bubble-launch{position:fixed;bottom:22px;width:64px;height:64px;border:0;border-radius:50%%;background:linear-gradient(135deg,'+color+',#313bd8);box-shadow:0 15px 40px rgba(47,52,135,.34);z-index:2147483647;cursor:pointer;display:flex;align-items:center;justify-content:center;color:#fff}.vgon-unread{position:absolute;right:-3px;top:-3px;min-width:20px;height:20px;border-radius:999px;background:#ef4444;color:#fff;font-size:11px;align-items:center;justify-content:center;border:2px solid #fff;display:none}.vgon-robot{position:relative;border-radius:50%%;background:linear-gradient(145deg,#f7f8ff,#dce3ff);box-shadow:inset 0 0 0 1px rgba(255,255,255,.75);display:flex;align-items:center;justify-content:center}.vgon-robot-antenna{position:absolute;top:10%%;width:2px;height:12%%;background:#5b64d8}.vgon-robot-antenna:before{content:"";position:absolute;left:-3px;top:-4px;width:8px;height:8px;background:#5b64d8;border-radius:50%%}.vgon-robot-head{width:58%%;height:38%%;background:#1d2a73;border-radius:14px;position:relative;box-shadow:inset 0 -5px 0 rgba(0,0,0,.12)}.vgon-robot-head span,.vgon-robot-head i{position:absolute;top:34%%;width:8px;height:8px;background:#b9f7ff;border-radius:50%%}.vgon-robot-head span{left:23%%}.vgon-robot-head i{right:23%%}.vgon-robot-head b{position:absolute;left:34%%;bottom:20%%;width:32%%;height:2px;background:#b9f7ff;border-radius:4px}.vgon-robot-dot{position:absolute;right:14%%;bottom:10%%;width:18%%;height:18%%;background:#80df72;border-radius:50%%;border:3px solid #fff}.vgon-system{text-align:center;color:#7b8399;background:#f3f4f8;border-radius:999px;padding:6px 12px;font-size:12px;margin:10px auto;width:max-content}.vgon-media-link{display:inline-flex;color:inherit}.vgon-error{display:none;color:#ef4444;font-size:12px;margin-top:-8px;margin-bottom:8px;width:100%%;text-align:left}@keyframes vgonBlink{0%%,80%%,100%%{opacity:.35}40%%{opacity:1}}@media(max-width:520px){.vgon-panel{width:calc(100vw - 18px);height:calc(100vh - 18px);bottom:9px!important;right:9px!important;left:9px!important;border-radius:18px}.vgon-header{height:104px;padding:20px 16px 16px;gap:10px}.vgon-title{font-size:15px}.vgon-end-chat,.vgon-min-btn{width:32px;height:32px;font-size:20px}.vgon-welcome{padding:22px 28px}.vgon-bubble-launch{bottom:18px!important}}';
    document.head.appendChild(style);
    var panel=document.createElement("div");
    panel.id="vgon-panel";panel.className="vgon-widget vgon-panel";panel.style[side]="22px";
    panel.innerHTML='<div class="vgon-header">'+iconRobot(64)+'<div style="z-index:1"><div class="vgon-title">'+esc(cfg.name||"Atendimento Online")+'</div><div class="vgon-online">Online</div></div><div class="vgon-actions"><button id="vgon-end-btn" class="vgon-end-chat" title="Encerrar atendimento" aria-label="Encerrar atendimento">×</button><button id="vgon-min-btn" class="vgon-min-btn" title="Minimizar chat" aria-label="Minimizar chat">⌄</button></div></div><div class="vgon-body"><div id="vgon-welcome" class="vgon-welcome"><div class="vgon-wave">👋</div><h2>Bem-vindo! 👋</h2><p>Para iniciar o atendimento, informe seus dados. Assim conseguimos ajudar você melhor.</p><div class="vgon-field"><label>Nome completo</label><div class="vgon-input-wrap">♡<input id="vgon-name" placeholder="Digite seu nome completo" value="'+esc(savedName)+'"></div></div><div class="vgon-field"><label>E-mail</label><div class="vgon-input-wrap">✉<input id="vgon-email" placeholder="Digite seu e-mail" value="'+esc(savedContact)+'"></div></div><div id="vgon-error" class="vgon-error">Informe nome e e-mail ou telefone para iniciar.</div><button id="vgon-start" class="vgon-start">Iniciar atendimento&nbsp;&nbsp; →</button><div class="vgon-secure">⌔ Suas informações estão seguras e<br>não serão compartilhadas.</div></div><div id="vgon-chat" class="vgon-chat"><div id="vgon-log" class="vgon-log"></div><div id="vgon-typing" class="vgon-typing"></div><form id="vgon-form" class="vgon-composer"><div class="vgon-compose-box"><button type="button" id="vgon-attach" class="vgon-attach" title="Anexar">⌕</button><input id="vgon-file" type="file" style="display:none"><input id="vgon-message" placeholder="Digite sua mensagem..." autocomplete="off"></div><button type="submit" class="vgon-send" title="Enviar">➤</button></form></div></div>';
    var bubble=document.createElement("button");
    bubble.id="vgon-bubble";bubble.type="button";bubble.className="vgon-widget vgon-bubble-launch";bubble.style[side]="22px";bubble.innerHTML=iconRobot(42)+'<span id="vgon-unread" class="vgon-unread">0</span>';
    document.body.appendChild(panel);document.body.appendChild(bubble);
    bubble.onclick=openPanel;
    panel.querySelector("#vgon-min-btn").onclick=minimizePanel;
    panel.querySelector("#vgon-end-btn").onclick=function(){
      if(!conversationId){minimizePanel();return;}
      if(!confirm("Deseja encerrar esta conversa?"))return;
      fetch(apiBase+"/api/widget/"+widgetId+"/close",{method:"POST",headers:{"Content-Type":"application/json","X-Widget-Session":sessionToken},body:JSON.stringify({conversation_id:conversationId,visitor_id:visitorId})}).then(function(){sessionToken="";localStorage.removeItem("vgon_ws");handleConversationClosed();}).catch(function(){handleConversationClosed();});
    };
    panel.querySelector("#vgon-start").onclick=function(){
      var nameEl=panel.querySelector("#vgon-name"), emailEl=panel.querySelector("#vgon-email"), err=document.getElementById("vgon-error");
      var name=nameEl.value.trim(), contact=emailEl.value.trim();
      if(!name||!contact){if(err)err.style.display="block";return;}
      if(err)err.style.display="none";
      savedName=name;savedContact=contact;localStorage.setItem("vgon_wn",name);localStorage.setItem("vgon_we",contact);
      setScreen("chat");
      var log=document.getElementById("vgon-log");
      if(log&&log.childNodes.length===0){appendMsg(log,(cfg.greeting_message||"Olá! 👋\nComo podemos ajudar você hoje?"),false,color,"welcome-"+Date.now(),"","",null,"text","");}
    };
    panel.querySelector("#vgon-attach").onclick=function(){var f=document.getElementById("vgon-file");if(f)f.click();};
    panel.querySelector("#vgon-file").onchange=function(){if(this.files&&this.files[0]){sendFile(this.files[0]);this.value="";}};
    panel.querySelector("#vgon-form").onsubmit=function(e){e.preventDefault();var input=panel.querySelector("#vgon-message");var msg=input.value.trim();if(!msg)return;input.value="";sendMessage(msg);};
    if(conversationId||savedName&&savedContact){setScreen("chat");connectWS();poll();}else{setScreen("welcome");}
    pollTimer=setInterval(poll,5000);
  });
})();`, widgetID, apiBase)
		// Sites without a declared charset would garble the accents.
		c.Type("js", "utf-8")
		return c.SendString(script)
	}
}

// ============================================
// TAGS
// ============================================

func GetTags(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)

		rows, _ := svc.DB.Query("SELECT id, name, color FROM tags WHERE company_id = $1 ORDER BY name", companyID)

		var tags []map[string]string
		if rows != nil {
			defer rows.Close()
			for rows.Next() {
				var id, name, color string
				rows.Scan(&id, &name, &color)
				tags = append(tags, map[string]string{"id": id, "name": name, "color": color})
			}
		}

		return c.JSON(fiber.Map{"tags": tags})
	}
}

func CreateTag(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)

		var body struct {
			Name  string `json:"name"`
			Color string `json:"color"`
		}
		c.BodyParser(&body)
		body.Name = strings.TrimSpace(body.Name)
		if body.Name == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o nome da etiqueta"})
		}
		var exists bool
		_ = svc.DB.QueryRow("SELECT EXISTS (SELECT 1 FROM tags WHERE company_id = $1 AND LOWER(TRIM(name)) = LOWER($2))", companyID, body.Name).Scan(&exists)
		if exists {
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": "Já existe uma etiqueta com este nome"})
		}

		if body.Color == "" {
			body.Color = "#3B82F6"
		}

		id := uuid.New().String()
		if _, err := svc.DB.Exec("INSERT INTO tags (id, company_id, name, color) VALUES ($1, $2, $3, $4)", id, companyID, body.Name, body.Color); err != nil {
			log.Printf("[TAGS] failed to create tag: %v", err)
			return storageError(c, err, "Não foi possível criar a etiqueta")
		}

		return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id, "name": body.Name, "color": body.Color})
	}
}

func DeleteTag(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		tagID := c.Params("id")

		if _, err := svc.DB.Exec("DELETE FROM tags WHERE id = $1 AND company_id = $2", tagID, companyID); err != nil {
			log.Printf("[TAGS] failed to delete tag %s: %v", tagID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível excluir a etiqueta"})
		}
		return c.JSON(fiber.Map{"message": "Tag deleted"})
	}
}

// ============================================
// QUICK REPLIES
// ============================================

func GetQuickReplies(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)

		rows, _ := svc.DB.Query(`
			SELECT id, shortcut, title, content, category, created_at
			FROM quick_replies WHERE company_id = $1 ORDER BY shortcut
		`, companyID)

		var replies []map[string]interface{}
		if rows != nil {
			defer rows.Close()
			for rows.Next() {
				var id, shortcut, content string
				var title, category *string
				var createdAt string
				rows.Scan(&id, &shortcut, &title, &content, &category, &createdAt)
				replies = append(replies, map[string]interface{}{
					"id": id, "shortcut": shortcut, "title": title,
					"content": content, "category": category, "created_at": createdAt,
				})
			}
		}

		return c.JSON(fiber.Map{"quick_replies": replies})
	}
}

// quickReplyShortcutTaken ignores the reply being edited (exceptID), so one
// that was already repeated can still have its text changed.
func quickReplyShortcutTaken(db *sql.DB, companyID, shortcut, exceptID string) bool {
	var taken bool
	_ = db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM quick_replies WHERE company_id = $1 AND LOWER(TRIM(shortcut)) = LOWER($2) AND id::text <> $3
		) AND NOT EXISTS (
			SELECT 1 FROM quick_replies WHERE id::text = $3 AND LOWER(TRIM(shortcut)) = LOWER($2)
		)
	`, companyID, shortcut, exceptID).Scan(&taken)
	return taken
}

func CreateQuickReply(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		userID := c.Locals("user_id").(string)

		var body struct {
			Shortcut string `json:"shortcut"`
			Title    string `json:"title"`
			Content  string `json:"content"`
			Category string `json:"category"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}

		body.Shortcut = strings.TrimSpace(body.Shortcut)
		if body.Shortcut == "" || strings.TrimSpace(body.Content) == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Atalho e conteúdo são obrigatórios"})
		}
		if quickReplyShortcutTaken(svc.DB, companyID, body.Shortcut, "") {
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": "Já existe uma resposta rápida com este atalho"})
		}

		id := uuid.New().String()
		_, err := svc.DB.Exec(`
			INSERT INTO quick_replies (id, company_id, shortcut, title, content, category, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
		`, id, companyID, body.Shortcut, body.Title, body.Content, body.Category, userID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.Status(fiber.StatusCreated).JSON(fiber.Map{
			"id": id, "shortcut": body.Shortcut, "title": body.Title,
			"content": body.Content, "category": body.Category,
		})
	}
}

func UpdateQuickReply(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		replyID := c.Params("id")

		var body struct {
			Shortcut string `json:"shortcut"`
			Title    string `json:"title"`
			Content  string `json:"content"`
			Category string `json:"category"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}

		body.Shortcut = strings.TrimSpace(body.Shortcut)
		if body.Shortcut == "" || strings.TrimSpace(body.Content) == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Atalho e conteúdo são obrigatórios"})
		}
		if quickReplyShortcutTaken(svc.DB, companyID, body.Shortcut, replyID) {
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": "Já existe uma resposta rápida com este atalho"})
		}

		result, err := svc.DB.Exec(`
			UPDATE quick_replies SET shortcut = $1, title = $2, content = $3, category = $4, updated_at = NOW()
			WHERE id = $5 AND company_id = $6
		`, body.Shortcut, body.Title, body.Content, body.Category, replyID, companyID)
		if err != nil {
			log.Printf("[QUICK_REPLIES] failed to update %s: %v", replyID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível salvar a resposta rápida"})
		}
		if rowsAffected(result) == 0 {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Resposta rápida não encontrada"})
		}

		return c.JSON(fiber.Map{"message": "Quick reply updated"})
	}
}

func DeleteQuickReply(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		replyID := c.Params("id")

		_, err := svc.DB.Exec("DELETE FROM quick_replies WHERE id = $1 AND company_id = $2", replyID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{"message": "Quick reply deleted"})
	}
}

// ============================================
// USERS
// ============================================

func GetUsers(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)

		rows, _ := svc.DB.Query(`
			SELECT u.id, u.name, u.email, u.avatar_url, u.is_active, u.is_online,
			       COALESCE(u.availability_status, 'online'), r.name as role_name
			FROM users u
			LEFT JOIN roles r ON u.role_id = r.id
			WHERE u.company_id = $1 ORDER BY u.name
		`, companyID)

		var users []map[string]interface{}
		if rows != nil {
			defer rows.Close()
			for rows.Next() {
				var id, name, email, availabilityStatus string
				var avatarURL, roleName *string
				var isActive, isOnline bool
				rows.Scan(&id, &name, &email, &avatarURL, &isActive, &isOnline, &availabilityStatus, &roleName)
				users = append(users, map[string]interface{}{
					"id": id, "name": name, "email": email, "avatar_url": avatarURL,
					"is_active": isActive, "is_online": isOnline, "availability_status": availabilityStatus, "role_name": roleName,
				})
			}
		}

		return c.JSON(fiber.Map{"users": users})
	}
}
