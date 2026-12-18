package handlers

import (
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/evocrm/backend/internal/middleware"
	"github.com/evocrm/backend/internal/services"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

// customerCompanySaveError turns a raw Postgres error from an insert/update
// into a status code + user-facing message. Without this, a duplicate CNPJ
// surfaced as the raw driver error ("pq: duplicate key value violates
// unique constraint ...") straight to the UI instead of a clear message.
func customerCompanySaveError(err error) (int, string) {
	if pqErr, ok := err.(*pq.Error); ok && pqErr.Code == "23505" {
		if pqErr.Constraint == "idx_customer_companies_company_cnpj" {
			return fiber.StatusConflict, "Já existe uma empresa cadastrada com esse CNPJ"
		}
		return fiber.StatusConflict, "Já existe um registro com esses dados"
	}
	if pqErr, ok := err.(*pq.Error); ok && pqErr.Code == "22001" {
		return fiber.StatusBadRequest, "Um dos campos está longo demais. No estado, use a sigla (ex.: SP)"
	}
	log.Printf("[CUSTOMER_COMPANIES] failed to save company: %v", err)
	return fiber.StatusInternalServerError, "Não foi possível salvar a empresa"
}

type customerCompanyPayload struct {
	Name                      string `json:"name"`
	CNPJ                      string `json:"cnpj"`
	TradeName                 string `json:"trade_name"`
	LegalName                 string `json:"legal_name"`
	Email                     string `json:"email"`
	Phone                     string `json:"phone"`
	City                      string `json:"city"`
	State                     string `json:"state"`
	Address                   string `json:"address"`
	InitialResponseSLAMinutes int    `json:"initial_response_sla_minutes"`
	ResolutionSLAMinutes      int    `json:"resolution_sla_minutes"`
	IsActive                  *bool  `json:"is_active"`
}

// likeLiteral makes % and _ typed in a search match themselves.
var likeLiteral = strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`)

func ListCustomerCompanies(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		search := strings.TrimSpace(c.Query("search"))
		args := []interface{}{companyID}
		query := `
			SELECT id, COALESCE(name, trade_name, legal_name, 'Empresa'), cnpj, trade_name, legal_name, email, phone, city, state, address,
			       COALESCE(initial_response_sla_minutes, 30), COALESCE(resolution_sla_minutes, 240),
			       COALESCE(is_active, true), COALESCE(created_at, NOW()), COALESCE(updated_at, NOW())
			FROM customer_companies
			WHERE company_id = $1
		`
		if search != "" {
			// cnpj is always stored punctuation-formatted (see services.FormatCNPJ), so a
			// plain ILIKE on the raw search text misses it whenever the user
			// searches with different punctuation than what's stored (or no
			// punctuation at all) — making an existing company look like it
			// doesn't exist, right up until saving reports it as a duplicate.
			// Also match without any punctuation.
			searchCNPJ := services.CleanCNPJ(search)
			if searchCNPJ != "" {
				query += " AND (name ILIKE $2 OR cnpj ILIKE $2 OR trade_name ILIKE $2 OR legal_name ILIKE $2 OR regexp_replace(UPPER(COALESCE(cnpj, '')), '[^0-9A-Z]', '', 'g') LIKE '%' || $3 || '%')"
				args = append(args, "%"+likeLiteral.Replace(search)+"%", searchCNPJ)
			} else {
				query += " AND (name ILIKE $2 OR cnpj ILIKE $2 OR trade_name ILIKE $2 OR legal_name ILIKE $2)"
				args = append(args, "%"+likeLiteral.Replace(search)+"%")
			}
		}
		query += " ORDER BY name"

		rows, err := svc.DB.Query(query, args...)
		if err != nil {
			log.Printf("[CUSTOMER_COMPANIES] failed to list companies for tenant %s: %v", companyID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		defer rows.Close()

		items := []fiber.Map{}
		for rows.Next() {
			item, err := scanCustomerCompany(rows)
			if err == nil {
				items = append(items, item)
			} else {
				log.Printf("[CUSTOMER_COMPANIES] failed to scan company for tenant %s: %v", companyID, err)
			}
		}
		if err := rows.Err(); err != nil {
			log.Printf("[CUSTOMER_COMPANIES] failed to read companies for tenant %s: %v", companyID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		return c.JSON(fiber.Map{"companies": items})
	}
}

func CreateCustomerCompany(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		var body customerCompanyPayload
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}
		if strings.TrimSpace(body.Name) == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o nome da empresa"})
		}
		if body.InitialResponseSLAMinutes <= 0 {
			body.InitialResponseSLAMinutes = 30
		}
		if body.ResolutionSLAMinutes <= 0 {
			body.ResolutionSLAMinutes = 240
		}
		isActive := true
		if body.IsActive != nil {
			isActive = *body.IsActive
		}

		id := uuid.New().String()
		_, err := svc.DB.Exec(`
			INSERT INTO customer_companies
			(id, company_id, name, cnpj, trade_name, legal_name, email, phone, city, state, address,
			 initial_response_sla_minutes, resolution_sla_minutes, is_active)
			VALUES ($1,$2,$3,NULLIF($4,''),$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
		`, id, companyID, strings.TrimSpace(body.Name), services.FormatCNPJ(body.CNPJ), body.TradeName, body.LegalName,
			body.Email, body.Phone, body.City, strings.ToUpper(strings.TrimSpace(body.State)), body.Address,
			body.InitialResponseSLAMinutes, body.ResolutionSLAMinutes, isActive)
		if err != nil {
			status, msg := customerCompanySaveError(err)
			return c.Status(status).JSON(fiber.Map{"error": msg})
		}
		return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id})
	}
}

func UpdateCustomerCompany(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		id := c.Params("id")
		var body customerCompanyPayload
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
		}
		if strings.TrimSpace(body.Name) == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o nome da empresa"})
		}
		if body.InitialResponseSLAMinutes <= 0 {
			body.InitialResponseSLAMinutes = 30
		}
		if body.ResolutionSLAMinutes <= 0 {
			body.ResolutionSLAMinutes = 240
		}
		isActive := true
		if body.IsActive != nil {
			isActive = *body.IsActive
		}

		result, err := svc.DB.Exec(`
			UPDATE customer_companies SET
				name=$1, cnpj=NULLIF($2,''), trade_name=$3, legal_name=$4, email=$5, phone=$6,
				city=$7, state=$8, address=$9, initial_response_sla_minutes=$10,
				resolution_sla_minutes=$11, is_active=$12, updated_at=NOW()
			WHERE id=$13 AND company_id=$14
		`, strings.TrimSpace(body.Name), services.FormatCNPJ(body.CNPJ), body.TradeName, body.LegalName, body.Email, body.Phone,
			body.City, strings.ToUpper(strings.TrimSpace(body.State)), body.Address, body.InitialResponseSLAMinutes,
			body.ResolutionSLAMinutes, isActive, id, companyID)
		if err != nil {
			status, msg := customerCompanySaveError(err)
			return c.Status(status).JSON(fiber.Map{"error": msg})
		}
		if rowsAffected(result) == 0 {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Empresa não encontrada"})
		}
		refreshOpenConversationSLA(svc.DB, companyID, id)
		return c.JSON(fiber.Map{"message": "Company updated"})
	}
}

func DeleteCustomerCompany(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		id := c.Params("id")
		result, err := svc.DB.Exec("DELETE FROM customer_companies WHERE id = $1 AND company_id = $2", id, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		if rowsAffected(result) == 0 {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Empresa não encontrada"})
		}
		return c.JSON(fiber.Map{"message": "Company deleted"})
	}
}

func LookupCNPJ(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		cnpj := services.CleanCNPJ(c.Params("cnpj"))
		if !services.IsCNPJ(cnpj) {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "CNPJ inválido"})
		}
		client := http.Client{Timeout: 12 * time.Second}
		data, source, err := lookupCNPJData(client, cnpj)
		if err != nil {
			return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{
			"cnpj":       services.FormatCNPJ(cnpj),
			"name":       coalesceString(data["nome_fantasia"], data["fantasia"], data["razao_social"], data["nome"]),
			"trade_name": coalesceString(data["nome_fantasia"], data["fantasia"]),
			"legal_name": coalesceString(data["razao_social"], data["nome"]),
			"email":      coalesceString(data["email"]),
			"phone":      coalesceString(data["ddd_telefone_1"], data["telefone"]),
			"city":       coalesceString(data["municipio"]),
			"state":      coalesceString(data["uf"]),
			"address":    strings.TrimSpace(fmt.Sprintf("%s, %s - %s", coalesceString(data["logradouro"]), coalesceString(data["numero"]), coalesceString(data["bairro"]))),
			"source":     source,
		})
	}
}

func lookupCNPJData(client http.Client, cnpj string) (map[string]interface{}, string, error) {
	if data, statusCode, err := fetchCNPJJSON(client, "https://brasilapi.com.br/api/cnpj/v1/"+cnpj); err == nil && statusCode == http.StatusOK {
		return data, "brasilapi", nil
	}

	data, statusCode, err := fetchCNPJJSON(client, "https://www.receitaws.com.br/v1/cnpj/"+cnpj)
	if err != nil {
		return nil, "", fmt.Errorf("Falha ao consultar CNPJ")
	}
	if statusCode == http.StatusOK && strings.ToUpper(coalesceString(data["status"])) != "ERROR" {
		return data, "receitaws", nil
	}
	if statusCode == http.StatusNotFound || strings.ToUpper(coalesceString(data["status"])) == "ERROR" {
		return nil, "", fmt.Errorf("CNPJ não encontrado")
	}
	if statusCode == http.StatusTooManyRequests {
		return nil, "", fmt.Errorf("Limite de consultas de CNPJ atingido. Tente novamente em alguns minutos")
	}
	return nil, "", fmt.Errorf("Serviço de CNPJ indisponível no momento")
}

func fetchCNPJJSON(client http.Client, url string) (map[string]interface{}, int, error) {
	resp, err := client.Get(url)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	var data map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, resp.StatusCode, err
	}
	return data, resp.StatusCode, nil
}

func ExportCustomerCompanySLAReport(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		companyID := c.Locals("company_id").(string)
		customerCompanyID := c.Query("company_id")
		filter := ""
		args := []interface{}{companyID}
		if customerCompanyID != "" {
			filter = " AND cc.id = $2"
			args = append(args, customerCompanyID)
		}
		// A supervisor gets the conversations of the supervised teams, as on screen.
		if role, _ := c.Locals("role_slug").(string); middleware.RestrictedConversations(role) {
			args = append(args, c.Locals("user_id").(string))
			filter += " AND " + middleware.ConversationVisibilitySQL(role, "conv", len(args))
		}

		rows, err := svc.DB.Query(`
			SELECT cc.name, COALESCE(cc.cnpj,''), COALESCE(ct.name,''), COALESCE(ct.phone,''), conv.id,
			       conv.created_at, conv.first_response_at, conv.resolved_at,
			       COALESCE(ROUND(EXTRACT(EPOCH FROM (conv.first_response_at - conv.created_at))/60)::text, ''),
			       COALESCE(ROUND(EXTRACT(EPOCH FROM (conv.resolved_at - conv.created_at))/60)::text, ''),
			       CASE WHEN conv.first_response_due_at IS NULL THEN 'sem prazo'
			            WHEN COALESCE(conv.first_response_at, NOW()) > conv.first_response_due_at THEN 'não'
			            WHEN conv.first_response_at IS NOT NULL THEN 'sim'
			            WHEN conv.status = 'resolved' THEN 'sem resposta'
			            ELSE 'em andamento' END,
			       CASE WHEN conv.resolution_due_at IS NULL THEN 'sem prazo'
			            WHEN COALESCE(conv.resolved_at, NOW()) > conv.resolution_due_at THEN 'não'
			            WHEN conv.resolved_at IS NOT NULL THEN 'sim'
			            ELSE 'em andamento' END
			FROM conversations conv
			JOIN contacts ct ON conv.contact_id = ct.id
			JOIN customer_companies cc ON COALESCE(conv.customer_company_id, ct.customer_company_id) = cc.id
			WHERE conv.company_id = $1`+filter+`
			ORDER BY cc.name, conv.created_at DESC
		`, args...)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		defer rows.Close()

		c.Set("Content-Type", "text/csv; charset=utf-8")
		c.Set("Content-Disposition", "attachment; filename=relatorio-sla-empresas.csv")
		// What Excel in Portuguese needs to open the file directly: the mark
		// that tells it is UTF-8 and the semicolon as separator.
		_, _ = c.Response().BodyWriter().Write([]byte("\uFEFF"))
		writer := csv.NewWriter(c.Response().BodyWriter())
		writer.Comma = ';'
		_ = writer.Write([]string{"empresa", "cnpj", "contato", "telefone", "conversa", "inicio", "primeira_resposta", "resolucao", "min_primeira_resposta", "min_resolucao", "sla_inicial_ok", "sla_resolucao_ok"})
		for rows.Next() {
			var companyName, cnpj, contactName, phone, convID, firstMinutes, resolutionMinutes, firstOK, resolutionOK string
			var createdAt, firstResponseAt, resolvedAt sql.NullTime
			if err := rows.Scan(&companyName, &cnpj, &contactName, &phone, &convID, &createdAt, &firstResponseAt, &resolvedAt, &firstMinutes, &resolutionMinutes, &firstOK, &resolutionOK); err != nil {
				log.Printf("[CUSTOMER_COMPANIES] failed to read SLA report row: %v", err)
				continue
			}
			_ = writer.Write([]string{
				csvText(companyName), csvText(cnpj), csvText(contactName), reportPhone(phone), convID, reportTime(createdAt),
				reportTime(firstResponseAt), reportTime(resolvedAt), firstMinutes, resolutionMinutes, firstOK, resolutionOK,
			})
		}
		writer.Flush()
		return nil
	}
}

// csvText keeps a name typed by a customer from being run as a formula.
func csvText(value string) string {
	if value != "" && strings.ContainsRune("=+-@\t\r", rune(value[0])) {
		return "'" + value
	}
	return value
}

// reportPhone formats the number so Excel does not turn it into 5,53E+12.
func reportPhone(phone string) string {
	if strings.HasPrefix(phone, "55") && (len(phone) == 12 || len(phone) == 13) {
		number := phone[4:]
		return "(" + phone[2:4] + ") " + number[:len(number)-4] + "-" + number[len(number)-4:]
	}
	return csvText(phone)
}

func reportTime(value sql.NullTime) string {
	if !value.Valid {
		return ""
	}
	location, err := time.LoadLocation("America/Sao_Paulo")
	if err != nil {
		location = time.FixedZone("BRT", -3*60*60)
	}
	return value.Time.In(location).Format("02/01/2006 15:04")
}

func scanCustomerCompany(rows *sql.Rows) (fiber.Map, error) {
	var id, name string
	var cnpj, tradeName, legalName, email, phone, city, state, address sql.NullString
	var initial, resolution int
	var active bool
	var createdAt, updatedAt time.Time
	err := rows.Scan(&id, &name, &cnpj, &tradeName, &legalName, &email, &phone, &city, &state, &address, &initial, &resolution, &active, &createdAt, &updatedAt)
	return fiber.Map{
		"id": id, "name": name, "cnpj": nullString(cnpj), "trade_name": nullString(tradeName), "legal_name": nullString(legalName),
		"email": nullString(email), "phone": nullString(phone), "city": nullString(city), "state": nullString(state), "address": nullString(address),
		"initial_response_sla_minutes": initial, "resolution_sla_minutes": resolution, "is_active": active, "created_at": createdAt, "updated_at": updatedAt,
	}, err
}

func refreshOpenConversationSLA(db *sql.DB, tenantID, customerCompanyID string) {
	if _, err := db.Exec(`
		UPDATE conversations conv
		SET customer_company_id = cc.id,
		    first_response_due_at = conv.created_at + (cc.initial_response_sla_minutes || ' minutes')::interval,
		    resolution_due_at = conv.created_at + (cc.resolution_sla_minutes || ' minutes')::interval
		FROM customer_companies cc
		WHERE conv.company_id = $1
		  AND cc.id = $2
		  AND conv.status != 'resolved'
		  AND (
		    conv.customer_company_id = cc.id
		    OR EXISTS (
		      SELECT 1
		      FROM contacts ct
		      WHERE ct.id = conv.contact_id AND ct.customer_company_id = cc.id
		    )
		  )
	`, tenantID, customerCompanyID); err != nil {
		log.Printf("[CUSTOMER_COMPANIES] failed to refresh SLA for company %s customer_company %s: %v", tenantID, customerCompanyID, err)
	}
}

func coalesceString(values ...interface{}) string {
	for _, value := range values {
		if s, ok := value.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func nullString(value sql.NullString) string {
	if value.Valid {
		return value.String
	}
	return ""
}

func formatNullTime(value sql.NullTime) string {
	if value.Valid {
		return value.Time.Format(time.RFC3339)
	}
	return ""
}
