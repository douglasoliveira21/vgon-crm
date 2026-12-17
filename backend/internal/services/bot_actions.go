package services

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// --- Triggers ---

// startFlowsFor starts the company's active flows of the given trigger types
// on a conversation. It serves events other than an incoming message.
func (e *BotEngine) startFlowsFor(companyID, conversationID string, triggerTypes []string, matches func([]BotNode) bool) {
	if CompanySuspended(e.db, companyID) {
		return
	}
	var contactID, phone, instanceName string
	err := e.db.QueryRow(`
		SELECT COALESCE(c.contact_id::text, ''), COALESCE(ct.phone, ''), COALESCE(wi.instance_name, '')
		FROM conversations c
		LEFT JOIN contacts ct ON ct.id = c.contact_id
		LEFT JOIN whatsapp_instances wi ON wi.channel_id = c.channel_id AND wi.company_id = c.company_id
		WHERE c.id = $1 AND c.company_id = $2
	`, conversationID, companyID).Scan(&contactID, &phone, &instanceName)
	if err != nil {
		log.Printf("[BOT] Could not load conversation %s for %v flows: %v", conversationID, triggerTypes, err)
		return
	}

	rows, err := e.db.Query(`
		SELECT flow.id, COALESCE(published.trigger_type, flow.trigger_type),
		       COALESCE(published.nodes, flow.nodes), COALESCE(published.edges, flow.edges),
		       COALESCE(published.stop_on_match, flow.stop_on_match)
		FROM bot_flows flow
		LEFT JOIN bot_flow_versions published
		  ON published.flow_id = flow.id AND published.version = flow.published_version
		WHERE flow.company_id = $1 AND flow.is_active = true
			AND COALESCE(published.trigger_type, flow.trigger_type) = ANY($2)
		ORDER BY COALESCE(published.priority, flow.priority) DESC, flow.created_at ASC
	`, companyID, pq.Array(triggerTypes))
	if err != nil {
		log.Printf("[BOT] Failed to query %v flows for company %s: %v", triggerTypes, companyID, err)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var flowID, triggerType string
		var stopOnMatch bool
		var nodesJSON, edgesJSON json.RawMessage
		if err := rows.Scan(&flowID, &triggerType, &nodesJSON, &edgesJSON, &stopOnMatch); err != nil {
			continue
		}
		nodes, err := parseBotNodes(nodesJSON)
		if err != nil || len(nodes) == 0 || (matches != nil && !matches(nodes)) {
			continue
		}
		if !e.reserveExecution(flowID, conversationID, contactID, false) {
			continue
		}
		log.Printf("[BOT] Triggering flow %s (%s) for conversation %s", flowID, triggerType, conversationID)
		e.enqueueFlow(botFlowJobPayload{
			FlowID: flowID, TriggerType: triggerType, CompanyID: companyID,
			ConversationID: conversationID, ContactID: contactID, InstanceName: instanceName,
			Phone: phone, Nodes: nodesJSON, Edges: edgesJSON,
		})
		if stopOnMatch {
			return
		}
	}
}

// openConversationOf returns the contact's latest unfinished conversation. A
// flow talks inside a conversation, so without one there is nothing to start.
func (e *BotEngine) openConversationOf(companyID, contactID string) string {
	var id string
	e.db.QueryRow(`
		SELECT id::text FROM conversations
		WHERE company_id = $1 AND contact_id = $2 AND status <> 'resolved'
		ORDER BY last_message_at DESC NULLS LAST, created_at DESC
		LIMIT 1
	`, companyID, contactID).Scan(&id)
	return id
}

// TriggerTagAdded runs after a person tags a contact. Tags added by the bot
// itself do not come here, so two flows cannot keep tagging each other awake.
func (e *BotEngine) TriggerTagAdded(companyID, contactID, tagID string) {
	conversationID := e.openConversationOf(companyID, contactID)
	if conversationID == "" {
		return
	}
	var tagName string
	if err := e.db.QueryRow("SELECT name FROM tags WHERE id = $1 AND company_id = $2", tagID, companyID).Scan(&tagName); err != nil {
		return
	}
	e.startFlowsFor(companyID, conversationID, []string{"tag_added", "trigger_tag_added"}, func(nodes []BotNode) bool {
		wanted := getTriggerConfigString(nodes, "trigger_tag_added", "tag_name")
		return wanted == "" || foldText(wanted) == foldText(tagName)
	})
}

// TriggerFunnelStage runs after a person puts a deal in a funnel stage.
func (e *BotEngine) TriggerFunnelStage(companyID, dealID string) {
	var contactID, stageID string
	if err := e.db.QueryRow(`
		SELECT COALESCE(contact_id::text, ''), stage_id::text FROM deals WHERE id = $1 AND company_id = $2
	`, dealID, companyID).Scan(&contactID, &stageID); err != nil || contactID == "" {
		return
	}
	conversationID := e.openConversationOf(companyID, contactID)
	if conversationID == "" {
		return
	}
	e.startFlowsFor(companyID, conversationID, []string{"trigger_funnel_stage"}, func(nodes []BotNode) bool {
		wanted := getTriggerConfigString(nodes, "trigger_funnel_stage", "stage_id")
		return wanted == "" || wanted == stageID
	})
}

// isFirstMessageOfContact backs the "contact created" trigger: the bot can
// only talk to a contact once there is a conversation, so it starts on the
// first message this contact ever sends.
func (e *BotEngine) isFirstMessageOfContact(companyID, contactID string) bool {
	var count int
	err := e.db.QueryRow(`
		SELECT COUNT(*) FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE c.company_id = $1 AND c.contact_id = $2 AND m.sender_type = 'contact'
	`, companyID, contactID).Scan(&count)
	return err == nil && (count <= 1 || e.firstMessagesTogether("contact_id", contactID))
}

// firstMessagesTogether reports whether everything written so far is the
// customer's opening burst ("oi", "tudo bem?") with no flow started yet. When
// both are stored before the bot looks, neither is "the first" by counting.
// column is conversation_id or contact_id.
func (e *BotEngine) firstMessagesTogether(column, id string) bool {
	var together bool
	err := e.db.QueryRow(`
		SELECT COALESCE(BOOL_AND(m.sender_type = 'contact') AND MIN(m.created_at) > NOW() - INTERVAL '30 seconds', false)
		   AND NOT EXISTS (SELECT 1 FROM bot_executions WHERE `+column+` = $1)
		FROM messages m
		WHERE m.conversation_id IN (SELECT id FROM (SELECT id, id AS conversation_id, contact_id FROM conversations) c WHERE `+column+` = $1)
		  AND m.metadata ->> 'campaign_id' IS NULL
	`, id).Scan(&together)
	return err == nil && together
}

// campaignReplyMatches reports whether the message being handled is the
// contact's reply to a campaign (see markCampaignReply).
func (e *BotEngine) campaignReplyMatches(nodes []BotNode, contactID string) bool {
	var matches bool
	err := e.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM campaign_contacts
			WHERE contact_id = $1 AND status = 'replied' AND replied_at > NOW() - INTERVAL '1 minute'
			  AND ($2 = '' OR campaign_id::text = $2)
		)
	`, contactID, getTriggerConfigString(nodes, "trigger_campaign_replied", "campaign_id")).Scan(&matches)
	return err == nil && matches
}

// markCampaignReply records the first message a contact sends in the week
// after a campaign as the reply to it.
func (s *EvolutionService) markCampaignReply(companyID, contactID string) {
	var campaignID string
	err := s.db.QueryRow(`
		UPDATE campaign_contacts SET status = 'replied', replied_at = NOW()
		WHERE id = (
			SELECT latest.id FROM campaign_contacts latest
			JOIN campaigns c ON c.id = latest.campaign_id
			LEFT JOIN channels ch ON ch.id = c.channel_id
			WHERE latest.contact_id = $1 AND c.company_id = $2 AND COALESCE(ch.type, 'whatsapp') <> 'email'
			  AND latest.sent_at > NOW() - INTERVAL '7 days'
			ORDER BY latest.sent_at DESC
			LIMIT 1
		) AND status IN ('sent', 'delivered', 'read')
		RETURNING campaign_id::text
	`, contactID, companyID).Scan(&campaignID)
	if err == sql.ErrNoRows {
		return
	}
	if err != nil {
		log.Printf("[CAMPAIGNS] failed to record reply of contact %s: %v", contactID, err)
		return
	}
	s.refreshCampaignCounters(campaignID)
}

// keywordsMatch reports whether the message has one of the comma-separated
// keywords. A keyword matches from the start of a word ("boleto" also finds
// "boletos"), and a very short one must be the whole word: "oi" is not in
// "depois" nor in "oito".
func keywordsMatch(keywords, message string) bool {
	message = foldText(message)
	for _, keyword := range strings.Split(keywords, ",") {
		keyword = foldText(keyword)
		if keyword == "" {
			continue
		}
		runes := []rune(keyword)
		for start := 0; start <= len(message)-len(keyword); {
			index := strings.Index(message[start:], keyword)
			if index < 0 {
				break
			}
			begin, end := start+index, start+index+len(keyword)
			before, after := []rune(message[:begin]), []rune(message[end:])
			startsWord := len(before) == 0 || !isWordRune(before[len(before)-1]) || !isWordRune(runes[0])
			endsWord := len(after) == 0 || !isWordRune(after[0]) || len(runes) > 3
			if startsWord && endsWord {
				return true
			}
			start = end
		}
	}
	return false
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// --- Conditions ---

var oppositeOperator = map[string]string{
	"not_equals": "equals", "not_equal": "equals", "diferente": "equals", "diferente_de": "equals", "!=": "equals",
	"not_contains": "contains", "nao_contem": "contains", "não_contém": "contains", "nao_contém": "contains",
}

// compareAny applies an operator to a field with several values, such as the
// contact's tags: "é igual a" needs one that matches, "é diferente de" needs
// none. Joining them in one text made "é igual a" fail with two tags.
func compareAny(actual []string, expected, operator string) bool {
	switch operator {
	case "is_empty", "vazio":
		return len(actual) == 0
	case "is_not_empty", "nao_vazio", "não_vazio":
		return len(actual) > 0
	}
	if opposite, negative := oppositeOperator[operator]; negative {
		return !compareAny(actual, expected, opposite)
	}
	for _, value := range actual {
		if compareCondition(value, expected, operator) {
			return true
		}
	}
	return false
}

var weekdayPrefixes = map[string]time.Weekday{
	"dom": time.Sunday, "sun": time.Sunday, "seg": time.Monday, "mon": time.Monday,
	"ter": time.Tuesday, "tue": time.Tuesday, "qua": time.Wednesday, "wed": time.Wednesday,
	"qui": time.Thursday, "thu": time.Thursday, "sex": time.Friday, "fri": time.Friday,
	"sab": time.Saturday, "sat": time.Saturday,
}

// weekdayMatches compares today with the days typed in the block, one or
// more, in Portuguese or English ("sábado, domingo").
func weekdayMatches(today time.Weekday, expected, operator string) bool {
	found := false
	for _, word := range strings.FieldsFunc(foldText(expected), func(r rune) bool { return !unicode.IsLetter(r) }) {
		if len(word) < 3 {
			continue
		}
		if day, ok := weekdayPrefixes[word[:3]]; ok && day == today {
			found = true
		}
	}
	if _, negative := oppositeOperator[operator]; negative {
		return !found
	}
	return found
}

// --- Variables ---

var variablePattern = regexp.MustCompile(`\{\{\s*([^{}]+?)\s*\}\}`)

// variableName lets "{{Nome Completo}}" find what was saved as "nome_completo".
func variableName(name string) string {
	return strings.ReplaceAll(foldText(strings.Trim(strings.TrimSpace(name), "{}")), " ", "_")
}

// ConversationProtocol is the number quoted to the customer as {{protocolo}}.
// Searching for it in the conversation list finds the conversation.
func ConversationProtocol(conversationID string) string {
	if len(conversationID) < 8 {
		return ""
	}
	return strings.ToUpper(conversationID[:8])
}

// saveAnswer keeps the contact's answer under the name given in "Salvar
// resposta em". A number picked from a menu is saved as the option's text.
func (e *BotEngine) saveAnswer(execID string, node BotNode, message string) {
	name := variableName(getStringValue(getNodeConfig(node)["save_as"]))
	if name == "" {
		return
	}
	answer := strings.TrimSpace(message)
	options := menuOptions(node)
	if number, err := strconv.Atoi(stripSymbolEdges(foldText(answer))); err == nil && number >= 1 && number <= len(options) {
		answer = options[number-1]
	}
	if _, err := e.db.Exec(`
		UPDATE bot_executions
		SET context = COALESCE(context, '{}'::jsonb) || jsonb_build_object('variables',
			COALESCE(context -> 'variables', '{}'::jsonb) || jsonb_build_object($1::text, $2::text))
		WHERE id = $3
	`, name, answer, execID); err != nil {
		log.Printf("[BOT] Failed to save answer %q of execution %s: %v", name, execID, err)
	}
}

// savedAnswers returns what the conversation's latest flow has saved so far.
func (e *BotEngine) savedAnswers(conversationID string) map[string]string {
	answers := map[string]string{}
	var raw []byte
	if err := e.db.QueryRow(`
		SELECT COALESCE(context -> 'variables', '{}'::jsonb) FROM bot_executions
		WHERE conversation_id = $1 ORDER BY started_at DESC LIMIT 1
	`, conversationID).Scan(&raw); err == nil {
		json.Unmarshal(raw, &answers)
	}
	return answers
}

func (e *BotEngine) replaceVariables(text, companyID, conversationID, phone string) string {
	if !strings.Contains(text, "{{") {
		return text
	}
	var name, contactPhone, email, company, agent string
	e.db.QueryRow(`
		SELECT COALESCE(co.name, ''), COALESCE(co.phone, ''), COALESCE(co.email, ''), COALESCE(co.company_name, ''),
		       COALESCE(u.name, '')
		FROM conversations c
		JOIN contacts co ON c.contact_id = co.id
		LEFT JOIN users u ON u.id = c.assigned_to
		WHERE c.id = $1 AND c.company_id = $2
	`, conversationID, companyID).Scan(&name, &contactPhone, &email, &company, &agent)
	if name == "" {
		name = phone
	}
	if agent == "" {
		agent = "nossa equipe"
	}
	values := e.savedAnswers(conversationID)
	for key, value := range map[string]string{
		"nome": name, "telefone": contactPhone, "email": email, "empresa": company, "atendente": agent,
		"protocolo": ConversationProtocol(conversationID), "data_atual": businessNow().Format("02/01/2006"),
	} {
		values[key] = value
	}
	// An unknown name becomes nothing: the customer must not see "{{...}}".
	return variablePattern.ReplaceAllStringFunc(text, func(match string) string {
		return values[variableName(match)]
	})
}

// --- Actions ---

// MoveDeal puts a deal in a stage. The stage decides the outcome: sales
// metrics read the deal's status. Going back to an ordinary stage reopens it.
func MoveDeal(db *sql.DB, companyID, dealID, stageID string) error {
	_, err := db.Exec(`
		UPDATE deals d SET stage_id = target.id, status = next.status,
			won_at = CASE WHEN next.status = 'won' THEN COALESCE(d.won_at, NOW()) END,
			lost_at = CASE WHEN next.status = 'lost' THEN COALESCE(d.lost_at, NOW()) END,
			loss_reason = CASE WHEN next.status = 'lost' THEN d.loss_reason END,
			updated_at = NOW()
		FROM funnel_stages target, deals moved
		LEFT JOIN funnel_stages origin ON origin.id = moved.stage_id
		CROSS JOIN LATERAL (
			SELECT CASE WHEN t.is_won THEN 'won' WHEN t.is_lost THEN 'lost'
				WHEN origin.is_won OR origin.is_lost THEN 'open'
				ELSE COALESCE(moved.status, 'open') END AS status
			FROM funnel_stages t WHERE t.id = $1
		) next
		WHERE target.id = $1 AND moved.id = d.id AND d.id = $2 AND d.company_id = $3
	`, stageID, dealID, companyID)
	return err
}

// stageFunnel returns the funnel of a stage, if both are the company's.
func (e *BotEngine) stageFunnel(companyID, stageID string) (string, error) {
	var funnelID string
	err := e.db.QueryRow(`
		SELECT f.id::text FROM funnel_stages s JOIN funnels f ON f.id = s.funnel_id
		WHERE s.id::text = $1 AND f.company_id = $2
	`, stageID, companyID).Scan(&funnelID)
	if err == sql.ErrNoRows {
		return "", fmt.Errorf("a etapa do funil configurada não existe mais")
	}
	return funnelID, err
}

// openDeal returns the contact's latest open deal in a funnel, or "".
func (e *BotEngine) openDeal(companyID, contactID, funnelID string) (string, error) {
	var id string
	err := e.db.QueryRow(`
		SELECT id::text FROM deals
		WHERE company_id = $1 AND contact_id = $2 AND funnel_id = $3 AND COALESCE(status, 'open') = 'open'
		ORDER BY created_at DESC LIMIT 1
	`, companyID, contactID, funnelID).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return id, err
}

// skipBlock leaves a note for the team and lets the flow go on: a CRM block
// that cannot run must not leave the customer without an answer.
func (e *BotEngine) skipBlock(companyID, conversationID, label, reason string) error {
	return e.addBotExecutionNote(companyID, conversationID, fmt.Sprintf("O bloco \"%s\" não foi executado: %s.", label, reason))
}

func (e *BotEngine) nodeCreateDeal(config map[string]interface{}, companyID, conversationID, contactID, phone string) error {
	const label = "Criar oportunidade"
	stageID := getStringValue(config["stage_id"])
	if stageID == "" {
		return e.skipBlock(companyID, conversationID, label, "escolha o funil e a etapa na automação")
	}
	funnelID, err := e.stageFunnel(companyID, stageID)
	if err != nil {
		return e.skipBlock(companyID, conversationID, label, err.Error())
	}
	// A customer who goes through the menu twice is still one opportunity.
	if existing, err := e.openDeal(companyID, contactID, funnelID); err != nil || existing != "" {
		return err
	}
	title := strings.TrimSpace(e.replaceVariables(getStringValue(config["title"]), companyID, conversationID, phone))
	if title == "" {
		title = strings.TrimSpace(e.replaceVariables("{{nome}}", companyID, conversationID, phone))
	}
	if title == "" {
		title = "Oportunidade"
	}
	_, err = e.db.Exec(`
		INSERT INTO deals (id, company_id, funnel_id, stage_id, contact_id, title, value, assigned_to, origin, status, won_at, lost_at)
		SELECT $1, $2, $3, s.id, $5, $6, $7, (SELECT assigned_to FROM conversations WHERE id = $8), 'bot',
			CASE WHEN s.is_won THEN 'won' WHEN s.is_lost THEN 'lost' ELSE 'open' END,
			CASE WHEN s.is_won THEN NOW() END, CASE WHEN s.is_lost THEN NOW() END
		FROM funnel_stages s WHERE s.id = $4
	`, uuid.New().String(), companyID, funnelID, stageID, contactID, truncatePreview(title, 255), parseMoney(config["value"]), conversationID)
	return err
}

// parseMoney reads a number or a text such as "1.500,00".
func parseMoney(value interface{}) float64 {
	if number, ok := getNumber(value); ok {
		return number
	}
	text := getStringValue(value)
	if strings.Contains(text, ",") {
		text = strings.ReplaceAll(strings.ReplaceAll(text, ".", ""), ",", ".")
	}
	number, err := strconv.ParseFloat(text, 64)
	if err != nil || number < 0 {
		return 0
	}
	return number
}

func (e *BotEngine) nodeChangeFunnel(config map[string]interface{}, companyID, conversationID, contactID string) error {
	const label = "Alterar etapa funil"
	stageID := getStringValue(config["stage_id"])
	if stageID == "" {
		return e.skipBlock(companyID, conversationID, label, "escolha o funil e a etapa na automação")
	}
	funnelID, err := e.stageFunnel(companyID, stageID)
	if err != nil {
		return e.skipBlock(companyID, conversationID, label, err.Error())
	}
	dealID, err := e.openDeal(companyID, contactID, funnelID)
	if err != nil {
		return err
	}
	if dealID == "" {
		return e.skipBlock(companyID, conversationID, label, "o contato não tem oportunidade aberta neste funil")
	}
	return MoveDeal(e.db, companyID, dealID, stageID)
}

// nodeSendNotification leaves a note in the conversation and alerts the team,
// or one attendant, who is also mentioned in the note.
func (e *BotEngine) nodeSendNotification(config map[string]interface{}, companyID, conversationID, phone string) error {
	text := strings.TrimSpace(e.replaceVariables(getStringValue(config["message"]), companyID, conversationID, phone))
	if text == "" {
		return e.skipBlock(companyID, conversationID, "Notificação interna", "escreva o texto da notificação na automação")
	}
	agentID := getStringValue(config["agent_id"])
	note := "🔔 " + text
	if agentID != "" {
		var name string
		if err := e.db.QueryRow(`SELECT name FROM users WHERE id::text = $1 AND company_id = $2 AND is_active = true`, agentID, companyID).Scan(&name); err != nil {
			agentID = "" // gone: tell everyone instead of nobody
		} else {
			note = "🔔 @" + name + " " + text
		}
	}
	if err := e.addBotExecutionNote(companyID, conversationID, note); err != nil {
		return err
	}
	event := map[string]interface{}{"conversation_id": conversationID, "title": "Aviso do robô", "content": text}
	if agentID != "" {
		e.wsHub.SendToUser(agentID, "notification", event)
	} else {
		e.wsHub.BroadcastToCompany(companyID, "notification", event)
	}
	return nil
}

// mediaLink turns a file uploaded in the builder into a link WhatsApp can
// download. Addresses typed by hand are used as they are.
func (e *BotEngine) mediaLink(mediaURL string) string {
	if strings.HasPrefix(mediaURL, "/uploads/") && e.PublicMediaURL != nil {
		return e.PublicMediaURL(mediaURL)
	}
	return mediaURL
}
