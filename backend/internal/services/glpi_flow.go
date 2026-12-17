package services

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/evocrm/backend/internal/safe"
	"github.com/evocrm/backend/internal/websocket"
	"github.com/google/uuid"
)

// GLPIFlowState tracks the multi-step GLPI ticket creation flow per conversation
type GLPIFlowState struct {
	Step         string `json:"step"`          // current step
	Mode         string `json:"mode"`          // flow mode: open_ticket | check_status | check_cnpj
	ContactID    string `json:"contact_id"`    // contact for resuming the parent bot flow
	EntitySearch string `json:"entity_search"` // legacy entity name search
	EntityCNPJ   string `json:"entity_cnpj"`   // normalized CNPJ searched
	EntityID     int    `json:"entity_id"`     // confirmed entity ID
	EntityName   string `json:"entity_name"`   // confirmed entity name
	FullName     string `json:"full_name"`     // requester name
	Email        string `json:"email"`         // requester email
	Phone        string `json:"phone"`         // requester phone
	Title        string `json:"title"`         // ticket title
	Description  string `json:"description"`   // ticket description
	// Messages the description arrived in; only the last one opens the ticket.
	DescriptionParts int `json:"description_parts"`
	TicketID         int `json:"ticket_id"` // created ticket id
	Attempts         int `json:"attempts"`  // wrong answers in a row to the current question
}

// maxGLPIAttempts is how many wrong answers a question takes before the
// customer is sent back to the menu instead of being asked for ever.
const maxGLPIAttempts = 3

type GLPIFlowEngine struct {
	db    *sql.DB
	wsHub *websocket.Hub
	evo   *EvolutionService
	glpi  *GLPIService
	bot   *BotEngine
	cfg   struct {
		UserToken string
		CompanyID string
	}
	// One lock per conversation: each message arrives on its own goroutine,
	// and two of them reading the same step would both act on it.
	locks sync.Map
	// How long to wait after the last message before opening the ticket, so a
	// problem described in several messages becomes one ticket.
	descriptionWindow time.Duration
}

func NewGLPIFlowEngine(db *sql.DB, wsHub *websocket.Hub, evo *EvolutionService, glpi *GLPIService, userToken, companyID string) *GLPIFlowEngine {
	e := &GLPIFlowEngine{
		db:    db,
		wsHub: wsHub,
		evo:   evo,
		glpi:  glpi,

		descriptionWindow: 6 * time.Second,
	}
	e.cfg.UserToken = userToken
	e.cfg.CompanyID = companyID
	return e
}

func (e *GLPIFlowEngine) SetBotEngine(bot *BotEngine) {
	e.bot = bot
}

// Available reports whether a company may use the GLPI integration. It is one
// helpdesk account for the whole server, so the bot blocks need the same limit
// as the API routes: only the owner named in GLPI_COMPANY_ID or, while that is
// not set, the company of the server's administrators.
func (e *GLPIFlowEngine) Available(companyID string) bool {
	if e.cfg.CompanyID != "" {
		return companyID == e.cfg.CompanyID
	}
	var owner bool
	err := e.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM users WHERE company_id = $1 AND is_super_admin = true)`, companyID).Scan(&owner)
	return err == nil && owner
}

func (e *GLPIFlowEngine) lock(conversationID string) func() {
	value, _ := e.locks.LoadOrStore(conversationID, &sync.Mutex{})
	mutex := value.(*sync.Mutex)
	mutex.Lock()
	return mutex.Unlock
}

// unavailableResult is what the parent flow gets when GLPI could not be used:
// the CNPJ block has a branch for it, the others simply carry on.
func unavailableResult(mode string) string {
	if mode == "check_cnpj" {
		return "glpi_cnpj_not_found:error"
	}
	return "glpi_unavailable"
}

// StartGLPIFlow initiates the GLPI ticket creation flow for a conversation
func (e *GLPIFlowEngine) StartGLPIFlow(companyID, conversationID, contactID, instanceName, phone string, mode string) {
	// mode: "open_ticket", "check_status" or "check_cnpj"
	state := &GLPIFlowState{Mode: mode, ContactID: contactID, Phone: phone}

	blocked := ""
	if !e.Available(companyID) {
		blocked = "Bloco GLPI ignorado: a integração GLPI não está liberada para esta empresa."
	} else if phone == "" || e.resolveConversationInstance(companyID, conversationID, instanceName) == "" {
		blocked = "Bloco GLPI ignorado: ele só funciona em conversas do WhatsApp."
	}
	if blocked != "" {
		e.addInternalNote(companyID, conversationID, blocked)
		e.resumeBotWhenWaiting(companyID, conversationID, contactID, instanceName, phone, unavailableResult(mode))
		return
	}

	if mode == "check_status" {
		if _, _, _, ok := e.loadValidatedCNPJ(contactID); !ok {
			state.Step = "status_cnpj"
			e.saveState(conversationID, state)
			e.sendBotMessage(companyID, conversationID, instanceName, phone,
				"🔍 *Consultar Chamado*\n\nPrimeiro, digite o *CNPJ da empresa* (com ou sem pontuação).\n\nSe não tiver, responda *não tenho*.")
			return
		}
		state.Step = "ask_ticket_number"
		e.saveState(conversationID, state)
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			"🔍 *Consultar Chamado*\n\nPor favor, digite o *número do ticket* que deseja consultar."+e.wayOutHint(companyID, conversationID))
		return
	}

	if mode == "check_cnpj" {
		// If this contact already had a CNPJ validated against GLPI before, reuse
		// it instead of asking again.
		if cnpj, entityID, entityName, ok := e.loadValidatedCNPJ(contactID); ok {
			e.sendBotMessage(companyID, conversationID, instanceName, phone,
				fmt.Sprintf("✅ Você já está identificado como cliente:\n\n🏢 *Empresa:* %s\n📄 *CNPJ:* %s\n\nVou continuar o seu atendimento. 🙂", entityName, FormatCNPJ(cnpj)))
			e.resumeBotWhenWaiting(companyID, conversationID, contactID, instanceName, phone, fmt.Sprintf("glpi_cnpj_found:%d", entityID))
			return
		}

		state.Step = "cnpj_lookup"
		e.saveState(conversationID, state)
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			"🔎 *Consulta de Cliente*\n\nPara verificar se você já é nosso cliente, digite o *CNPJ da empresa* (com ou sem pontuação).\n\nSe não tiver, responda *não tenho*.")
		return
	}

	// Default: open_ticket
	state.Phone = phone

	// A CNPJ already validated for this contact (by the "consultar CNPJ" block
	// earlier in the flow, or in a past conversation) is reused. Asking for it
	// again right after the customer had just typed it made the flow feel
	// broken, and gave them a second chance to mistype it.
	if cnpj, entityID, entityName, ok := e.loadValidatedCNPJ(contactID); ok {
		state.EntityCNPJ = cnpj
		state.EntityID = entityID
		state.EntityName = entityName
		state.Step = "ask_full_name"
		e.saveState(conversationID, state)
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			fmt.Sprintf("🎫 *Abertura de Chamado*\n\n✅ Empresa identificada: *%s*\nCNPJ: *%s*\n\nAgora, informe seu *nome completo*:", entityName, FormatCNPJ(cnpj)))
		return
	}

	state.Step = "ask_entity"
	e.saveState(conversationID, state)

	e.sendBotMessage(companyID, conversationID, instanceName, phone,
		"🎫 *Abertura de Chamado*\n\nPara abrir um chamado, preciso de algumas informações.\n\nPrimeiro, digite o *CNPJ da empresa* (com ou sem pontuação).\n\nSe não tiver, responda *não tenho*.")
}

// HandleGLPIMessage processes user responses during the GLPI flow
func (e *GLPIFlowEngine) HandleGLPIMessage(companyID, conversationID, contactID, instanceName, phone, message string) bool {
	defer e.lock(conversationID)()

	state := e.loadState(conversationID)
	if state == nil {
		return false // No active GLPI flow
	}
	if contactID == "" {
		contactID = state.ContactID
	}
	if !e.Available(companyID) {
		e.CancelFlow(conversationID)
		e.resumeBotAfterCompletion(companyID, conversationID, contactID, instanceName, phone, unavailableResult(state.Mode))
		return true
	}

	// Photos and audios arrive without text and answered the question with
	// nothing. Once the problem is described they are just attachments.
	if strings.TrimSpace(message) == "" {
		if state.Step != "collect_description" {
			e.sendBotMessage(companyID, conversationID, instanceName, phone,
				"✍️ Recebi seu arquivo, mas preciso que você responda *por texto*, por favor:")
		}
		return true
	}

	// The ticket description is free text and is kept exactly as written.
	if state.Step != "ask_description" && state.Step != "collect_description" {
		message = normalizeBotInput(message)
	}

	if wantsGLPIMenu(state.Step, message) && e.hasMenu(companyID, conversationID) {
		e.sendBotMessage(companyID, conversationID, instanceName, phone, "Tudo bem! Voltando ao menu. 🙂")
		e.CancelFlow(conversationID)
		e.resumeBotAfterCompletion(companyID, conversationID, contactID, instanceName, phone, returnToMenuResult)
		return true
	}

	if wantsGLPIMenu(state.Step, message) || wantsOutOfGLPI(state.Step, message) {
		e.sendBotMessage(companyID, conversationID, instanceName, phone, "Tudo bem! Vou seguir com o seu atendimento sem essa informação. 🙂")
		result := unavailableResult(state.Mode)
		if state.Mode == "check_cnpj" {
			result = "glpi_cnpj_not_found"
		}
		e.CancelFlow(conversationID)
		e.resumeBotAfterCompletion(companyID, conversationID, contactID, instanceName, phone, result)
		return true
	}

	switch state.Step {
	case "cnpj_lookup":
		return e.handleCNPJLookup(companyID, conversationID, contactID, instanceName, phone, message, state)
	case "ask_entity":
		return e.handleAskEntity(companyID, conversationID, instanceName, phone, message, state)
	case "confirm_entity":
		return e.handleConfirmEntity(companyID, conversationID, instanceName, phone, message, state)
	case "ask_full_name":
		return e.handleAskFullName(companyID, conversationID, instanceName, phone, message, state)
	case "ask_email":
		return e.handleAskEmail(companyID, conversationID, instanceName, phone, message, state)
	case "ask_title":
		return e.handleAskTitle(companyID, conversationID, instanceName, phone, message, state)
	case "ask_description", "collect_description":
		return e.handleAskDescription(companyID, conversationID, contactID, instanceName, phone, message, state)
	case "status_cnpj":
		return e.handleStatusCNPJ(companyID, conversationID, instanceName, phone, message, state)
	case "ask_ticket_number":
		return e.handleAskTicketNumber(companyID, conversationID, contactID, instanceName, phone, message, state)
	default:
		return false
	}
}

// wantsGLPIMenu recognises a customer asking to go back to the menu. While the
// question is a number, any mention of it counts; in the questions answered
// with free text, only the bare request does.
func wantsGLPIMenu(step, message string) bool {
	answer := strings.Trim(foldText(message), " .,!*_")
	switch answer {
	case "menu", "voltar", "voltar ao menu", "voltar para o menu", "voltar pro menu", "menu principal":
		return true
	}
	switch step {
	case "ask_ticket_number":
		return strings.Contains(answer, "menu") || strings.HasPrefix(answer, "voltar") ||
			answer == "0" || answer == "nao" || strings.HasPrefix(answer, "nao ") ||
			answer == "sair" || answer == "cancelar"
	case "cnpj_lookup", "ask_entity", "confirm_entity", "status_cnpj":
		return strings.Contains(answer, "menu") || strings.HasPrefix(answer, "voltar")
	}
	return false
}

func (e *GLPIFlowEngine) hasMenu(companyID, conversationID string) bool {
	return e.bot != nil && e.bot.lastMenuNode(companyID, conversationID) != ""
}

// wayOutHint tells the customer how to leave the question.
func (e *GLPIFlowEngine) wayOutHint(companyID, conversationID string) string {
	if e.hasMenu(companyID, conversationID) {
		return "\n\nPara voltar, responda *menu*."
	}
	return "\n\nSe não tiver o número, responda *sair*."
}

// askAgain repeats a question after a wrong answer, always saying how to leave
// it. After maxGLPIAttempts it stops asking and gives the customer the menu
// back, or lets the bot flow go on when it has none.
func (e *GLPIFlowEngine) askAgain(companyID, conversationID, instanceName, phone, problem, question string, state *GLPIFlowState) bool {
	state.Attempts++
	if state.Attempts < maxGLPIAttempts {
		e.saveState(conversationID, state)
		e.sendBotMessage(companyID, conversationID, instanceName, phone, problem+" "+question+e.wayOutHint(companyID, conversationID))
		return true
	}
	result, next := unavailableResult(state.Mode), "Vou seguir com o seu atendimento."
	if state.Mode == "check_cnpj" {
		result = "glpi_cnpj_not_found"
	} else if e.hasMenu(companyID, conversationID) {
		result, next = returnToMenuResult, "Vou voltar ao menu para você escolher outra opção."
	}
	e.sendBotMessage(companyID, conversationID, instanceName, phone, problem+"\n\n"+next)
	e.addInternalNote(companyID, conversationID, fmt.Sprintf("GLPI: o cliente não conseguiu informar um dado válido após %d tentativas.", state.Attempts))
	e.CancelFlow(conversationID)
	e.resumeBotAfterCompletion(companyID, conversationID, state.ContactID, instanceName, phone, result)
	return true
}

// wantsOutOfGLPI recognises a customer who cannot or will not answer. Without
// it the CNPJ question repeated itself for as long as they kept writing.
func wantsOutOfGLPI(step, message string) bool {
	answer := strings.Trim(foldText(message), " .,!*_")
	switch answer {
	case "sair", "cancelar", "parar", "encerrar":
		return true
	case "atendente", "humano", "falar com atendente", "quero falar com um atendente":
		return step != "ask_description" && step != "collect_description"
	}
	switch step {
	case "cnpj_lookup", "ask_entity", "status_cnpj":
		if cnpjFromMessage(message) != "" {
			return false
		}
		if answer == "0" || answer == "nao" {
			return true
		}
		for _, phrase := range []string{"nao tenho", "nao sei", "nao possuo", "nao tem", "nao lembro", "sem cnpj", "atendente", "humano", "pessoa fisica"} {
			if strings.Contains(answer, phrase) {
				return true
			}
		}
	case "ask_ticket_number":
		return answer == "0" || strings.HasPrefix(answer, "nao ") || answer == "nao"
	}
	return false
}

// HasActiveFlow checks if a conversation has an active GLPI flow
func (e *GLPIFlowEngine) HasActiveFlow(conversationID string) bool {
	state := e.loadState(conversationID)
	return state != nil
}

func (e *GLPIFlowEngine) ActiveConversationForMessage(companyID, conversationID, contactID string) string {
	if e.HasActiveFlow(conversationID) {
		return conversationID
	}
	if contactID == "" {
		return ""
	}

	var activeConversationID string
	err := e.db.QueryRow(`
		SELECT gfs.conversation_id::text
		FROM glpi_flow_states gfs
		JOIN conversations c ON c.id = gfs.conversation_id
		WHERE c.company_id = $1
			AND c.contact_id = $2
			AND c.status != 'resolved'
			AND c.channel_id IS NOT DISTINCT FROM (SELECT channel_id FROM conversations WHERE id = $3)
		ORDER BY gfs.updated_at DESC
		LIMIT 1
	`, companyID, contactID, conversationID).Scan(&activeConversationID)
	if err != nil {
		return ""
	}
	if activeConversationID != conversationID {
		log.Printf("[GLPI-FLOW] Resuming active flow from conversation %s using response received in conversation %s", activeConversationID, conversationID)
	}
	return activeConversationID
}

// CancelFlow removes any active GLPI flow for a conversation
func (e *GLPIFlowEngine) CancelFlow(conversationID string) {
	e.db.Exec("DELETE FROM glpi_flow_states WHERE conversation_id = $1", conversationID)
}

// --- Step handlers ---

// abandon gives up on GLPI and lets the parent bot flow go on. Only cancelling
// left that flow waiting for an answer that would never come.
func (e *GLPIFlowEngine) abandon(companyID, conversationID string, state *GLPIFlowState, instanceName, phone string) {
	e.CancelFlow(conversationID)
	e.resumeBotAfterCompletion(companyID, conversationID, state.ContactID, instanceName, phone, unavailableResult(state.Mode))
}

// handleCNPJLookup runs the dedicated "sou cliente?" lookup block. It only
// checks whether the CNPJ exists as an Entity in GLPI, confirms the customer
// data when found, informs the user when not found, and in every terminal case
// resumes the parent bot flow so it can branch (found vs not_found) and move on.
func (e *GLPIFlowEngine) handleCNPJLookup(companyID, conversationID, contactID, instanceName, phone, message string, state *GLPIFlowState) bool {
	cnpj := cnpjFromMessage(message)
	if cnpj == "" {
		return e.askAgain(companyID, conversationID, instanceName, phone, "❌ CNPJ inválido.",
			"Digite os *14 caracteres do CNPJ*, com ou sem pontuação, ou responda *não tenho* para seguir sem ele.", state)
	}
	state.EntityCNPJ = cnpj
	if contactID == "" {
		contactID = state.ContactID
	}

	sessionToken, err := e.glpi.InitSession(e.cfg.UserToken)
	if err != nil {
		log.Printf("[GLPI-FLOW] CNPJ lookup: failed to init session: %v", err)
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			"⚠️ Não consegui consultar a base de clientes agora. Vou seguir com o atendimento mesmo assim.")
		e.finishCNPJLookup(companyID, conversationID, contactID, instanceName, phone, "glpi_cnpj_not_found:error")
		return true
	}
	defer e.glpi.KillSession(sessionToken)

	matches, err := e.glpi.FindEntitiesByCNPJ(sessionToken, cnpj)
	if err != nil {
		log.Printf("[GLPI-FLOW] CNPJ lookup failed: %v", err)
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			"⚠️ Não consegui consultar a base de clientes agora. Vou seguir com o atendimento mesmo assim.")
		e.finishCNPJLookup(companyID, conversationID, contactID, instanceName, phone, "glpi_cnpj_not_found:error")
		return true
	}

	if len(matches) == 0 {
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			fmt.Sprintf("ℹ️ Não localizei o CNPJ *%s* na nossa base como cliente.\n\nSem problemas, vou dar continuidade ao seu atendimento.", FormatCNPJ(cnpj)))
		e.finishCNPJLookup(companyID, conversationID, contactID, instanceName, phone, "glpi_cnpj_not_found")
		return true
	}

	// Found as customer: confirm the data back to the user.
	entity := matches[0]
	entityName := entity.CompleteName
	if entityName == "" {
		entityName = entity.Name
	}
	state.EntityID = entity.ID
	state.EntityName = entityName

	e.sendBotMessage(companyID, conversationID, instanceName, phone, buildCustomerFoundMessage(entity, cnpj))

	e.saveValidatedCNPJ(contactID, cnpj, entity.ID, entityName)

	e.finishCNPJLookup(companyID, conversationID, contactID, instanceName, phone, fmt.Sprintf("glpi_cnpj_found:%d", entity.ID))
	return true
}

// saveValidatedCNPJ remembers on the contact a CNPJ that GLPI recognised, so
// the question is not asked again here or in a later conversation.
func (e *GLPIFlowEngine) saveValidatedCNPJ(contactID, cnpj string, entityID int, entityName string) {
	if contactID == "" || !IsCNPJ(cnpj) {
		return
	}
	if _, err := e.db.Exec(`
		UPDATE contacts
		SET glpi_cnpj = $1,
		    glpi_entity_id = $2,
		    glpi_entity_name = $3,
		    glpi_validated_at = NOW(),
		    company_name = CASE WHEN company_name IS NULL OR company_name = '' THEN $3 ELSE company_name END,
		    updated_at = NOW()
		WHERE id = $4
	`, cnpj, entityID, entityName, contactID); err != nil {
		log.Printf("[GLPI-FLOW] failed to save validated CNPJ for contact %s: %v", contactID, err)
	}
}

// loadValidatedCNPJ returns a previously validated GLPI CNPJ for the contact,
// so the flow can skip asking for it again. Returns ok=false when the contact
// has no stored CNPJ (or when contactID is empty).
func (e *GLPIFlowEngine) loadValidatedCNPJ(contactID string) (cnpj string, entityID int, entityName string, ok bool) {
	if contactID == "" {
		return "", 0, "", false
	}
	var storedCNPJ sql.NullString
	var storedID sql.NullInt64
	var storedName sql.NullString
	err := e.db.QueryRow(`
		SELECT glpi_cnpj, glpi_entity_id, glpi_entity_name
		FROM contacts
		WHERE id = $1
	`, contactID).Scan(&storedCNPJ, &storedID, &storedName)
	if err != nil {
		return "", 0, "", false
	}
	cnpj = CleanCNPJ(storedCNPJ.String)
	if !IsCNPJ(cnpj) || !storedID.Valid || storedID.Int64 <= 0 {
		return "", 0, "", false
	}
	return cnpj, int(storedID.Int64), strings.TrimSpace(storedName.String), true
}

// finishCNPJLookup ends the dedicated lookup flow and hands control back to the
// parent bot flow with a result string so it can take the found/not_found edge.
func (e *GLPIFlowEngine) finishCNPJLookup(companyID, conversationID, contactID, instanceName, phone, result string) {
	e.CancelFlow(conversationID)
	e.resumeBotAfterCompletion(companyID, conversationID, contactID, instanceName, phone, result)
}

// buildCustomerFoundMessage renders the confirmation shown when the CNPJ is
// found in the GLPI customer base, including whatever cadastral data exists.
func buildCustomerFoundMessage(entity GLPIEntity, cnpj string) string {
	entityName := entity.CompleteName
	if entityName == "" {
		entityName = entity.Name
	}

	msg := "✅ *Cliente localizado na nossa base!*\n\n"
	msg += fmt.Sprintf("🏢 *Empresa:* %s\n", entityName)
	msg += fmt.Sprintf("📄 *CNPJ:* %s\n", FormatCNPJ(cnpj))
	if strings.TrimSpace(entity.Phone) != "" {
		msg += fmt.Sprintf("📞 *Telefone:* %s\n", strings.TrimSpace(entity.Phone))
	}
	if strings.TrimSpace(entity.Email) != "" {
		msg += fmt.Sprintf("📧 *E-mail:* %s\n", strings.TrimSpace(entity.Email))
	}
	location := joinNonEmpty(" - ", strings.TrimSpace(entity.Town), strings.TrimSpace(entity.State))
	if strings.TrimSpace(entity.Address) != "" {
		msg += fmt.Sprintf("📍 *Endereço:* %s\n", strings.TrimSpace(entity.Address))
	}
	if location != "" {
		msg += fmt.Sprintf("🗺️ *Local:* %s\n", location)
	}
	msg += "\nDados confirmados. Vou continuar o seu atendimento. 🙂"
	return msg
}

// joinNonEmpty joins the non-empty parts with the given separator.
func joinNonEmpty(sep string, parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			kept = append(kept, strings.TrimSpace(p))
		}
	}
	return strings.Join(kept, sep)
}

func (e *GLPIFlowEngine) handleAskEntity(companyID, conversationID, instanceName, phone, message string, state *GLPIFlowState) bool {
	state.EntityCNPJ = cnpjFromMessage(message)
	if state.EntityCNPJ == "" {
		return e.askAgain(companyID, conversationID, instanceName, phone, "❌ CNPJ inválido.",
			"Digite os *14 caracteres do CNPJ*, com ou sem pontuação, ou responda *não tenho* para seguir sem ele.", state)
	}

	sessionToken, err := e.glpi.InitSession(e.cfg.UserToken)
	if err != nil {
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			"❌ Não consegui conectar ao sistema de chamados. Tente novamente mais tarde.")
		e.abandon(companyID, conversationID, state, instanceName, phone)
		return true
	}
	defer e.glpi.KillSession(sessionToken)

	matches, err := e.glpi.FindEntitiesByCNPJ(sessionToken, state.EntityCNPJ)
	if err != nil {
		log.Printf("[GLPI-FLOW] Failed to search entity by CNPJ: %v", err)
		return e.askAgain(companyID, conversationID, instanceName, phone, "❌ Não consegui consultar o CNPJ agora.",
			"Digite o *CNPJ* novamente.", state)
	}

	if len(matches) == 0 {
		return e.askAgain(companyID, conversationID, instanceName, phone,
			fmt.Sprintf("❌ Nenhuma empresa encontrada com o CNPJ *%s*.", FormatCNPJ(state.EntityCNPJ)), "Confira os números e digite novamente.", state)
	}

	if len(matches) == 1 {
		return e.confirmEntityAndAskName(companyID, conversationID, instanceName, phone, state, matches[0])
	}

	// Build options message
	msg := fmt.Sprintf("🏢 Encontrei %d entidades com o CNPJ *%s*:\n", len(matches), FormatCNPJ(state.EntityCNPJ))
	for i, ent := range matches {
		if i >= 5 {
			msg += fmt.Sprintf("\n... e mais %d resultados.", len(matches)-5)
			break
		}
		displayName := ent.Name
		if ent.CompleteName != "" {
			displayName = ent.CompleteName
		}
		msg += fmt.Sprintf("\n*%d.* %s", i+1, displayName)
	}
	msg += "\n\nDigite o *número* da opção correta ou *0* para buscar novamente:"

	// Store matches in state temporarily (serialize IDs)
	matchIDs := make([]int, 0, len(matches))
	matchNames := make([]string, 0, len(matches))
	for i, m := range matches {
		if i >= 5 {
			break
		}
		matchIDs = append(matchIDs, m.ID)
		if m.CompleteName != "" {
			matchNames = append(matchNames, m.CompleteName)
		} else {
			matchNames = append(matchNames, m.Name)
		}
	}

	// Store in DB as JSON metadata
	metaJSON, _ := json.Marshal(map[string]interface{}{
		"match_ids":   matchIDs,
		"match_names": matchNames,
	})
	e.db.Exec("UPDATE glpi_flow_states SET metadata = $1 WHERE conversation_id = $2", string(metaJSON), conversationID)

	state.Step = "confirm_entity"
	state.Attempts = 0
	e.saveState(conversationID, state)
	e.sendBotMessage(companyID, conversationID, instanceName, phone, msg)
	return true
}

func (e *GLPIFlowEngine) handleConfirmEntity(companyID, conversationID, instanceName, phone, message string, state *GLPIFlowState) bool {
	choice := strings.TrimSpace(message)

	if choice == "0" {
		state.Step = "ask_entity"
		e.saveState(conversationID, state)
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			"Ok! Digite novamente o *CNPJ da empresa*:")
		return true
	}

	// Load metadata
	var metaStr string
	e.db.QueryRow("SELECT COALESCE(metadata, '{}') FROM glpi_flow_states WHERE conversation_id = $1", conversationID).Scan(&metaStr)

	var meta map[string]interface{}
	json.Unmarshal([]byte(metaStr), &meta)

	matchIDsRaw, _ := meta["match_ids"].([]interface{})
	matchNamesRaw, _ := meta["match_names"].([]interface{})

	// Parse choice as number
	var idx int
	fmt.Sscanf(choice, "%d", &idx)
	if idx < 1 || idx > len(matchIDsRaw) {
		return e.askAgain(companyID, conversationID, instanceName, phone, "❌ Opção inválida.",
			"Digite o *número* da opção ou *0* para buscar novamente.", state)
	}

	entityID := int(matchIDsRaw[idx-1].(float64))
	entityName := matchNamesRaw[idx-1].(string)

	return e.confirmEntityAndAskName(companyID, conversationID, instanceName, phone, state, GLPIEntity{
		ID: entityID, Name: entityName, CompleteName: entityName,
	})
}

func (e *GLPIFlowEngine) confirmEntityAndAskName(companyID, conversationID, instanceName, phone string, state *GLPIFlowState, entity GLPIEntity) bool {
	entityName := entity.CompleteName
	if entityName == "" {
		entityName = entity.Name
	}
	state.EntityID = entity.ID
	state.EntityName = entityName
	state.Step = "ask_full_name"
	e.saveState(conversationID, state)

	e.saveValidatedCNPJ(state.ContactID, state.EntityCNPJ, entity.ID, entityName)
	e.sendBotMessage(companyID, conversationID, instanceName, phone,
		fmt.Sprintf("✅ Empresa identificada: *%s*\nCNPJ: *%s*\n\nAgora, informe seu *nome completo*:", entityName, FormatCNPJ(state.EntityCNPJ)))
	return true
}

func (e *GLPIFlowEngine) handleAskFullName(companyID, conversationID, instanceName, phone, message string, state *GLPIFlowState) bool {
	name := strings.TrimSpace(message)
	if letters := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) {
			return r
		}
		return -1
	}, name); len([]rune(letters)) < 2 {
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			"❌ Não entendi. Digite o seu *nome completo*:")
		return true
	}
	state.FullName = name
	state.Step = "ask_email"
	e.saveState(conversationID, state)

	e.sendBotMessage(companyID, conversationID, instanceName, phone,
		fmt.Sprintf("👤 Nome: *%s*\n\nAgora, informe seu *e-mail de contato*:", state.FullName))
	return true
}

func (e *GLPIFlowEngine) handleAskEmail(companyID, conversationID, instanceName, phone, message string, state *GLPIFlowState) bool {
	email, ok := emailAnswer(message)
	if !ok {
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			"❌ E-mail inválido. Digite um e-mail como *nome@empresa.com.br* ou responda *não tenho*:")
		return true
	}
	state.Email = email
	state.Step = "ask_title"
	e.saveState(conversationID, state)

	confirmation := "📧 E-mail registrado!"
	if email == "" {
		confirmation = "Tudo bem, seguimos sem e-mail."
	}
	e.sendBotMessage(companyID, conversationID, instanceName, phone,
		confirmation+"\n\nAgora, descreva em poucas palavras o *título do problema*:")
	return true
}

func (e *GLPIFlowEngine) handleAskTitle(companyID, conversationID, instanceName, phone, message string, state *GLPIFlowState) bool {
	state.Title = strings.TrimSpace(message)
	state.Step = "ask_description"
	e.saveState(conversationID, state)

	e.sendBotMessage(companyID, conversationID, instanceName, phone,
		"📝 Título registrado!\n\nAgora, descreva com detalhes o *problema* que está ocorrendo:")
	return true
}

// handleAskDescription gathers the description. People often split it over
// several messages, so the ticket is only opened once they stop writing.
func (e *GLPIFlowEngine) handleAskDescription(companyID, conversationID, contactID, instanceName, phone, message string, state *GLPIFlowState) bool {
	state.Description = strings.TrimSpace(state.Description + "\n" + strings.TrimSpace(message))
	state.DescriptionParts++
	state.Step = "collect_description"
	e.saveState(conversationID, state)

	parts := state.DescriptionParts
	safe.Go("glpi-open-ticket", func() {
		time.Sleep(e.descriptionWindow)
		defer e.lock(conversationID)()
		latest := e.loadState(conversationID)
		if latest == nil || latest.Step != "collect_description" || latest.DescriptionParts != parts {
			return // cancelled, or a later message took over
		}
		e.openTicket(companyID, conversationID, contactID, instanceName, phone, latest)
	})
	return true
}

func (e *GLPIFlowEngine) openTicket(companyID, conversationID, contactID, instanceName, phone string, state *GLPIFlowState) {
	e.sendBotMessage(companyID, conversationID, instanceName, phone,
		"⏳ Aguarde, estou abrindo seu chamado...")

	sessionToken, err := e.glpi.InitSession(e.cfg.UserToken)
	if err != nil {
		log.Printf("[GLPI-FLOW] failed to init session: %v", err)
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			"❌ Não consegui conectar ao sistema de chamados. Tente novamente mais tarde.")
		e.abandon(companyID, conversationID, state, instanceName, phone)
		return
	}
	defer e.glpi.KillSession(sessionToken)

	email := state.Email
	if email == "" {
		email = "Não informado"
	}
	// GLPI reads this as HTML: unescaped, "<timeout>" vanished from the ticket.
	field := func(value string) string {
		return strings.ReplaceAll(html.EscapeString(value), "\n", "<br/>")
	}
	content := fmt.Sprintf(
		"<b>Solicitante:</b> %s<br/><b>E-mail:</b> %s<br/><b>Telefone:</b> %s<br/><b>Empresa:</b> %s<br/><br/><b>Descrição:</b><br/>%s",
		field(state.FullName), field(email), field(state.Phone), field(state.EntityName), field(state.Description),
	)

	ticket, err := e.glpi.CreateTicket(sessionToken, state.Title, content, state.EntityID, 1, 3)
	if err != nil {
		log.Printf("[GLPI-FLOW] failed to create ticket for conversation %s: %v", conversationID, err)
		e.addInternalNote(companyID, conversationID, "O GLPI recusou a abertura do chamado: "+err.Error())
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			"❌ Não consegui abrir o seu chamado agora. Tente novamente mais tarde.")
		e.abandon(companyID, conversationID, state, instanceName, phone)
		return
	}

	state.TicketID = ticket.ID
	e.CancelFlow(conversationID) // Flow completed

	// Success message
	successMsg := fmt.Sprintf(
		"✅ *Chamado aberto com sucesso!*\n\n"+
			"🎫 *Ticket #%d*\n"+
			"🏢 Empresa: %s\n"+
			"👤 Solicitante: %s\n"+
			"📧 E-mail: %s\n"+
			"📞 Telefone: %s\n"+
			"📋 Título: %s\n\n"+
			"Guarde o número *#%d* para acompanhar o status do seu chamado.",
		ticket.ID, state.EntityName, state.FullName, email, state.Phone, state.Title, ticket.ID,
	)
	e.sendBotMessage(companyID, conversationID, instanceName, phone, successMsg)
	e.resumeBotAfterCompletion(companyID, conversationID, contactID, instanceName, phone, fmt.Sprintf("glpi_ticket_opened:%d", ticket.ID))

	// Update contact info in CRM
	if contactID != "" {
		e.db.Exec("UPDATE contacts SET name = $1, email = COALESCE(NULLIF($2, ''), email), company_name = $3 WHERE id = $4 AND (name IS NULL OR name = '' OR name = phone)",
			state.FullName, state.Email, state.EntityName, contactID)
	}
}

// emailAnswer reads the reply to "what is your e-mail". Someone without one
// says so and gets an empty address; anything else must look like an address.
func emailAnswer(message string) (string, bool) {
	answer := strings.ToLower(strings.TrimSpace(message))
	for _, field := range strings.Fields(answer) {
		field = strings.Trim(field, "<>,;*")
		if address, err := mail.ParseAddress(field); err == nil && strings.Contains(address.Address[strings.LastIndex(address.Address, "@"):], ".") {
			return address.Address, true
		}
	}
	if !strings.Contains(answer, "@") {
		for _, refusal := range []string{"não", "nao", "sem email", "sem e-mail"} {
			if strings.HasPrefix(answer, refusal) {
				return "", true
			}
		}
	}
	return "", false
}

// handleStatusCNPJ identifies the company before a ticket lookup, since a
// ticket is only shown to the company it belongs to.
func (e *GLPIFlowEngine) handleStatusCNPJ(companyID, conversationID, instanceName, phone, message string, state *GLPIFlowState) bool {
	cnpj := cnpjFromMessage(message)
	if cnpj == "" {
		return e.askAgain(companyID, conversationID, instanceName, phone, "❌ CNPJ inválido.",
			"Digite os *14 caracteres do CNPJ*, com ou sem pontuação, ou responda *não tenho* para seguir sem ele.", state)
	}

	sessionToken, err := e.glpi.InitSession(e.cfg.UserToken)
	var matches []GLPIEntity
	if err == nil {
		defer e.glpi.KillSession(sessionToken)
		matches, err = e.glpi.FindEntitiesByCNPJ(sessionToken, cnpj)
	}
	if err != nil {
		log.Printf("[GLPI-FLOW] failed to identify company for ticket lookup: %v", err)
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			"❌ Não consegui consultar o sistema de chamados. Tente novamente mais tarde.")
		e.abandon(companyID, conversationID, state, instanceName, phone)
		return true
	}
	if len(matches) == 0 {
		return e.askAgain(companyID, conversationID, instanceName, phone,
			fmt.Sprintf("❌ Nenhuma empresa encontrada com o CNPJ *%s*.", FormatCNPJ(cnpj)), "Confira e digite novamente.", state)
	}

	name := matches[0].CompleteName
	if name == "" {
		name = matches[0].Name
	}
	e.saveValidatedCNPJ(state.ContactID, cnpj, matches[0].ID, name)
	state.EntityCNPJ = cnpj
	state.Step = "ask_ticket_number"
	state.Attempts = 0
	e.saveState(conversationID, state)
	e.sendBotMessage(companyID, conversationID, instanceName, phone,
		"✅ Empresa identificada!\n\nAgora, digite o *número do ticket* que deseja consultar."+e.wayOutHint(companyID, conversationID))
	return true
}

// ticketBelongsTo reports whether a ticket is in one of the company's
// entities or below them.
func (e *GLPIFlowEngine) ticketBelongsTo(sessionToken string, ticket *GLPITicket, cnpj string) (bool, error) {
	entities, err := e.glpi.FindEntitiesByCNPJ(sessionToken, cnpj)
	if err != nil {
		return false, err
	}
	for _, entity := range entities {
		if entity.ID == ticket.EntityID {
			return true, nil
		}
	}
	if ticket.EntityID <= 0 || len(entities) == 0 {
		return false, nil
	}
	owner, err := e.glpi.GetEntity(sessionToken, ticket.EntityID)
	if err != nil {
		return false, err
	}
	for _, entity := range entities {
		if entity.CompleteName != "" && strings.HasPrefix(owner.CompleteName, entity.CompleteName+" > ") {
			return true, nil
		}
	}
	return false, nil
}

var firstNumber = regexp.MustCompile(`\d+`)

func (e *GLPIFlowEngine) handleAskTicketNumber(companyID, conversationID, contactID, instanceName, phone, message string, state *GLPIFlowState) bool {
	// "#1234", "chamado 1234", "é o 1234".
	ticketID, _ := strconv.Atoi(firstNumber.FindString(message))
	if ticketID <= 0 {
		return e.askAgain(companyID, conversationID, instanceName, phone, "❌ Número inválido.",
			"Digite apenas o *número do ticket* (ex: 1234).", state)
	}

	sessionToken, err := e.glpi.InitSession(e.cfg.UserToken)
	if err != nil {
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			"❌ Não consegui conectar ao sistema de chamados. Tente novamente mais tarde.")
		e.abandon(companyID, conversationID, state, instanceName, phone)
		return true
	}
	defer e.glpi.KillSession(sessionToken)

	ticket, err := e.glpi.GetTicket(sessionToken, ticketID)
	if err != nil {
		log.Printf("[GLPI-FLOW] failed to get ticket %d: %v", ticketID, err)
		return e.askAgain(companyID, conversationID, instanceName, phone,
			fmt.Sprintf("❌ Chamado #%d não encontrado.", ticketID), "Verifique o número e tente novamente.", state)
	}

	// Ticket numbers are sequential, so anyone can guess another company's.
	cnpj := state.EntityCNPJ
	if cnpj == "" {
		cnpj, _, _, _ = e.loadValidatedCNPJ(contactID)
	}
	allowed, err := e.ticketBelongsTo(sessionToken, ticket, cnpj)
	if err != nil {
		log.Printf("[GLPI-FLOW] failed to check the owner of ticket %d: %v", ticketID, err)
		e.sendBotMessage(companyID, conversationID, instanceName, phone,
			"❌ Não consegui consultar o sistema de chamados. Tente novamente mais tarde.")
		e.abandon(companyID, conversationID, state, instanceName, phone)
		return true
	}
	if !allowed {
		log.Printf("[GLPI-FLOW] ticket %d (entity %d) does not belong to the company of conversation %s", ticketID, ticket.EntityID, conversationID)
		return e.askAgain(companyID, conversationID, instanceName, phone,
			fmt.Sprintf("❌ Chamado #%d não encontrado para a sua empresa.", ticketID), "Verifique o número e tente novamente.", state)
	}

	statusLabels := map[int]string{
		1: "🆕 Novo",
		2: "🔧 Em atendimento (atribuído)",
		3: "📋 Em atendimento (planejado)",
		4: "⏸️ Pendente",
		5: "✅ Solucionado",
		6: "🔒 Fechado",
	}

	statusLabel := statusLabels[ticket.Status]
	if statusLabel == "" {
		statusLabel = fmt.Sprintf("Status %d", ticket.Status)
	}

	msg := fmt.Sprintf(
		"🎫 *Chamado #%d*\n\n"+
			"📋 *Título:* %s\n"+
			"📊 *Status:* %s\n"+
			"📅 *Abertura:* %s\n"+
			"📅 *Última atualização:* %s",
		ticket.ID, ticket.Name, statusLabel, ticket.Date, ticket.DateMod,
	)

	e.sendBotMessage(companyID, conversationID, instanceName, phone, msg)
	e.CancelFlow(conversationID) // Done
	e.resumeBotAfterCompletion(companyID, conversationID, "", instanceName, phone, fmt.Sprintf("glpi_ticket_checked:%d", ticket.ID))
	return true
}

// --- Helpers ---

func (e *GLPIFlowEngine) sendBotMessage(companyID, conversationID, instanceName, phone, message string) {
	var externalID string
	instanceName = e.resolveConversationInstance(companyID, conversationID, instanceName)
	if instanceName == "" || phone == "" {
		e.addInternalNote(companyID, conversationID, fmt.Sprintf("Falha no envio GLPI: instancia='%s' telefone='%s'", instanceName, phone))
		return
	}

	externalID, err := e.evo.SendTextMessage(instanceName, phone, message)
	if err != nil {
		log.Printf("[GLPI-FLOW] Failed to send message to %s via %s: %v", phone, instanceName, err)
		e.addInternalNote(companyID, conversationID, fmt.Sprintf("Falha no envio GLPI para o cliente: %v", err))
		return
	}

	msgID := uuid.New().String()
	e.db.Exec(`
		INSERT INTO messages (id, conversation_id, company_id, sender_type, content, message_type, external_id, status)
		VALUES ($1, $2, $3, 'bot', $4, 'text', $5, 'sent')
	`, msgID, conversationID, companyID, message, externalID)

	e.db.Exec("UPDATE conversations SET last_message_at = NOW(), last_message_preview = $1 WHERE id = $2", truncatePreview(message, 100), conversationID)

	e.wsHub.BroadcastToCompany(companyID, "new_message", map[string]interface{}{
		"id": msgID, "conversation_id": conversationID,
		"sender_type": "bot", "content": message, "message_type": "text",
		"sender_name": "Assistente GLPI",
		"status":      "sent", "created_at": time.Now(),
	})

	log.Printf("[GLPI-FLOW] Sent message to %s", phone)
}

func (e *GLPIFlowEngine) resolveConversationInstance(companyID, conversationID, fallback string) string {
	var instanceName string
	err := e.db.QueryRow(`
		SELECT COALESCE(wi.instance_name, '')
		FROM conversations c
		LEFT JOIN whatsapp_instances wi ON wi.channel_id = c.channel_id AND wi.company_id = c.company_id
		WHERE c.id = $1 AND c.company_id = $2
		LIMIT 1
	`, conversationID, companyID).Scan(&instanceName)
	if err == nil && strings.TrimSpace(instanceName) != "" {
		instanceName = strings.TrimSpace(instanceName)
		if fallback != "" && fallback != instanceName {
			log.Printf("[GLPI-FLOW] Using conversation instance %s instead of stale instance %s for conversation %s", instanceName, fallback, conversationID)
		}
		return instanceName
	}
	return strings.TrimSpace(fallback)
}

func (e *GLPIFlowEngine) addInternalNote(companyID, conversationID, content string) {
	msgID := uuid.New().String()
	_, err := e.db.Exec(`
		INSERT INTO messages (id, conversation_id, company_id, sender_type, content, message_type, is_private, status)
		VALUES ($1, $2, $3, 'bot', $4, 'text', true, 'sent')
	`, msgID, conversationID, companyID, content)
	if err != nil {
		log.Printf("[GLPI-FLOW] Failed to save internal note: %v", err)
		return
	}

	e.wsHub.BroadcastToCompany(companyID, "new_message", map[string]interface{}{
		"id":              msgID,
		"conversation_id": conversationID,
		"sender_type":     "bot",
		"content":         content,
		"message_type":    "text",
		"is_private":      true,
		"sender_name":     "Assistente GLPI",
		"status":          "sent",
		"created_at":      time.Now(),
	})
}

func (e *GLPIFlowEngine) resumeBotAfterCompletion(companyID, conversationID, contactID, instanceName, phone, resultMessage string) {
	if e.bot == nil {
		return
	}
	if contactID == "" {
		_ = e.db.QueryRow("SELECT contact_id::text FROM conversations WHERE id = $1 AND company_id = $2", conversationID, companyID).Scan(&contactID)
	}
	e.bot.ResumeAfterExternalNode(companyID, conversationID, contactID, instanceName, phone, resultMessage)
}

func (e *GLPIFlowEngine) saveState(conversationID string, state *GLPIFlowState) {
	stateJSON, _ := json.Marshal(state)
	e.db.Exec(`
		INSERT INTO glpi_flow_states (conversation_id, state, updated_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (conversation_id) DO UPDATE SET state = $2, updated_at = NOW()
	`, conversationID, string(stateJSON))
}

func (e *GLPIFlowEngine) loadState(conversationID string) *GLPIFlowState {
	var stateStr string
	err := e.db.QueryRow("SELECT state FROM glpi_flow_states WHERE conversation_id = $1", conversationID).Scan(&stateStr)
	if err != nil {
		return nil
	}
	var state GLPIFlowState
	if err := json.Unmarshal([]byte(stateStr), &state); err != nil {
		return nil
	}
	return &state
}

// resumeBotWhenWaiting continues the parent bot flow once it has been marked
// as waiting on this block.
//
// The "already identified" shortcut finishes while the block is still
// executing, and the executor only marks the execution as external_wait after
// the block returns. Resuming immediately found nothing to resume and gave up,
// after which the flow was marked as waiting forever: the customer saw
// "Você já está identificado" and then silence. This runs off the executor's
// goroutine (it must be free to set the marker) and waits for the marker.
func (e *GLPIFlowEngine) resumeBotWhenWaiting(companyID, conversationID, contactID, instanceName, phone, resultMessage string) {
	safe.Go("glpi-resume", func() {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			var waiting bool
			if err := e.db.QueryRow(`
				SELECT EXISTS (
					SELECT 1 FROM bot_executions
					WHERE conversation_id = $1 AND status = 'external_wait'
				)
			`, conversationID).Scan(&waiting); err == nil && waiting {
				e.resumeBotAfterCompletion(companyID, conversationID, contactID, instanceName, phone, resultMessage)
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		log.Printf("[GLPI-FLOW] Gave up waiting for conversation %s to be marked external_wait; flow not resumed", conversationID)
	})
}
