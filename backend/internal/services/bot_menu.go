package services

import (
	"database/sql"
	"encoding/json"
	"log"
	"regexp"
	"strconv"
	"strings"
)

// maxInvalidMenuAnswers caps how often the bot repeats a menu in a row. The
// contact may be another system with its own auto-reply, and two bots
// answering each other would otherwise never stop.
const maxInvalidMenuAnswers = 3

const invalidMenuAnswerText = "Não entendi sua resposta. Por favor, digite o *número* de uma das opções."

var menuBranchNumber = regexp.MustCompile(`^(?:op[cç][aã]o\s*)?(\d{1,2})(?:\D|$)`)

var accentFolder = strings.NewReplacer(
	"á", "a", "à", "a", "â", "a", "ã", "a", "é", "e", "ê", "e", "í", "i",
	"ó", "o", "ô", "o", "õ", "o", "ú", "u", "ü", "u", "ç", "c",
)

func foldText(s string) string {
	return accentFolder.Replace(strings.ToLower(strings.TrimSpace(s)))
}

// menuOptions returns the option texts configured on a menu node, in the
// same order (and numbering) they are sent to the contact.
func menuOptions(node BotNode) []string {
	config := getNodeConfig(node)
	if options := getStringList(config["options"]); len(options) > 0 {
		return options
	}
	return getStringList(config["buttons"])
}

// numberMenuBranches maps option numbers to targets. Edges labeled "Opção N"
// by the builder keep that number; unlabeled edges from older flows fill the
// remaining numbers in their original order.
func numberMenuBranches(branches []BotEdge) map[int]string {
	byNumber := make(map[int]string, len(branches))
	var unnumbered []BotEdge
	for _, edge := range branches {
		if match := menuBranchNumber.FindStringSubmatch(strings.ToLower(strings.TrimSpace(edge.Label))); match != nil {
			number, _ := strconv.Atoi(match[1])
			if _, taken := byNumber[number]; !taken {
				byNumber[number] = edge.Target
				continue
			}
		}
		unnumbered = append(unnumbered, edge)
	}
	next := 1
	for _, edge := range unnumbered {
		for byNumber[next] != "" {
			next++
		}
		byNumber[next] = edge.Target
	}
	return byNumber
}

// shownNumbers translates the outputs' numbers to the ones the contact sees.
// Options left blank are not sent and the rest close ranks, so in "Vendas, -,
// Suporte" the third option is shown as 2.
func shownNumbers(node BotNode, byNumber map[int]string) map[int]string {
	config := getNodeConfig(node)
	list, _ := config["options"].([]interface{})
	if len(getStringList(config["options"])) == 0 {
		list, _ = config["buttons"].([]interface{})
	}
	blank := func(position int) bool {
		text, _ := list[position-1].(string)
		return strings.TrimSpace(text) == ""
	}
	shown, result := 0, make(map[int]string, len(byNumber))
	for position := 1; position <= len(list); position++ {
		if blank(position) {
			continue
		}
		shown++
		if target := byNumber[position]; target != "" {
			result[shown] = target
		} else if target := byNumber[shown]; target != "" && blank(shown) {
			result[shown] = target // outputs numbered without counting the blank
		}
	}
	if shown == 0 {
		return byNumber
	}
	for number, target := range byNumber {
		if number > len(list) { // outputs beyond the listed options
			result[number] = target
		}
	}
	return result
}

// FlowProblem tells what keeps a flow from working, or "" when it may be
// published. A question without text leaves the customer in silence, unless the
// block right before it already asks.
func FlowProblem(nodesJSON, edgesJSON []byte) string {
	nodes, err := parseBotNodes(nodesJSON)
	if err != nil {
		return ""
	}
	edges, _ := parseBotEdges(edgesJSON)
	types := map[string]string{}
	for _, node := range nodes {
		types[node.ID] = getNodeType(node)
	}
	for _, node := range nodes {
		switch types[node.ID] {
		case "ask_question", "ask_text", "ask_options":
		default:
			continue
		}
		if firstString(getNodeConfig(node), "question") != "" || firstString(node.Data, "question") != "" {
			continue
		}
		asked := false
		for _, edge := range edges {
			if edge.Target == node.ID {
				if !strings.HasPrefix(types[edge.Source], "send_") {
					asked = false
					break
				}
				asked = true
			}
		}
		if !asked {
			return "Há um bloco de pergunta sem texto. Escreva a pergunta antes de publicar."
		}
	}
	return ""
}

// chooseNextNodeIDForResponse resolves the contact's answer to the next node.
// The second result is false when the node branches and the answer matches
// none of the options, so the caller can ask again instead of guessing.
func chooseNextNodeIDForResponse(node BotNode, outgoing []BotEdge, response string) (string, bool) {
	branches := make([]BotEdge, 0, len(outgoing))
	for _, edge := range outgoing {
		if !strings.Contains(strings.ToLower(edge.Label), "timeout") {
			branches = append(branches, edge)
		}
	}
	if len(branches) == 0 {
		return "", true
	}
	nodeType := getNodeType(node)
	if len(branches) == 1 || nodeType == "ask_email" || nodeType == "ask_phone" {
		return branches[0].Target, true
	}

	byNumber := shownNumbers(node, numberMenuBranches(branches))
	answer := foldText(normalizeBotInput(response))
	if number, err := strconv.Atoi(stripSymbolEdges(answer)); err == nil {
		target, ok := byNumber[number]
		return target, ok
	}
	if len([]rune(answer)) < 2 {
		return "", false
	}

	// Answer typed as text: an exact option first, then one unambiguous
	// partial match ("quero suporte" for "Suporte").
	texts := map[string]string{}
	for index, option := range menuOptions(node) {
		if target := byNumber[index+1]; target != "" {
			texts[foldText(option)] = target
		}
	}
	for _, edge := range branches {
		if label := foldText(edge.Label); label != "" {
			texts[label] = edge.Target
		}
	}
	if target, ok := texts[answer]; ok {
		return target, true
	}
	found := ""
	for text, target := range texts {
		partial := (len(answer) >= 3 && strings.Contains(text, answer)) ||
			(len(text) >= 3 && strings.Contains(answer, text))
		if !partial {
			continue
		}
		if found != "" && found != target {
			return "", false
		}
		found = target
	}
	return found, found != ""
}

// returnToMenuResult is how an external block (GLPI) asks the flow to show the
// last menu again instead of following its own output.
const returnToMenuResult = "return_to_menu"

func isMenuNode(node BotNode, outgoing []BotEdge) bool {
	switch getNodeType(node) {
	case "ask_options", "buttons", "send_buttons", "send_list", "list_options":
		return true
	case "ask_question", "ask_text", "wait_response":
		// Menus written as plain text branch on the answer.
		branches := 0
		for _, edge := range outgoing {
			if !strings.Contains(strings.ToLower(edge.Label), "timeout") {
				branches++
			}
		}
		return branches > 1
	}
	return false
}

// lastMenuNode returns the last menu the customer saw in the flow now running
// in the conversation, or "" when it has shown none.
func (e *BotEngine) lastMenuNode(companyID, conversationID string) string {
	var execID string
	var nodesJSON, edgesJSON json.RawMessage
	err := e.db.QueryRow(`
		SELECT be.id, COALESCE(published.nodes, bf.nodes), COALESCE(published.edges, bf.edges)
		FROM bot_executions be
		JOIN bot_flows bf ON bf.id = be.flow_id
		LEFT JOIN bot_flow_versions published
		  ON published.flow_id = bf.id AND published.version = bf.published_version
		WHERE be.conversation_id = $1 AND bf.company_id = $2 AND be.status IN ('running', 'external_wait')
		ORDER BY be.started_at DESC
		LIMIT 1
	`, conversationID, companyID).Scan(&execID, &nodesJSON, &edgesJSON)
	if err != nil {
		return ""
	}
	nodes, err := parseBotNodes(nodesJSON)
	if err != nil {
		return ""
	}
	edges, _ := parseBotEdges(edgesJSON)
	outgoing := buildOutgoingEdges(edges)
	menus := map[string]bool{}
	for _, node := range nodes {
		if isMenuNode(node, outgoing[node.ID]) {
			menus[node.ID] = true
		}
	}

	rows, err := e.db.Query(`
		SELECT node_id FROM bot_execution_events
		WHERE execution_id = $1 AND event_type = 'execution_waiting' AND status = 'waiting' AND node_id IS NOT NULL
		ORDER BY created_at DESC
	`, execID)
	if err != nil {
		log.Printf("[BOT] Failed to find the last menu of execution %s: %v", execID, err)
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var nodeID string
		if rows.Scan(&nodeID) == nil && menus[nodeID] {
			return nodeID
		}
	}
	return ""
}

// repeatMenu asks again after an answer that matches no option. The execution
// stays waiting, so a valid answer still works after the bot goes quiet.
func (e *BotEngine) repeatMenu(execID string, node BotNode, companyID, conversationID, contactID, instanceName, phone string) {
	var attempts int
	err := e.db.QueryRow(`
		UPDATE bot_executions
		SET context = COALESCE(context, '{}'::jsonb) || jsonb_build_object(
			'invalid_answers', CASE
				WHEN (context ->> 'invalid_answer_at')::timestamptz > NOW() - INTERVAL '30 minutes'
				THEN COALESCE((context ->> 'invalid_answers')::int, 0) + 1
				ELSE 1
			END,
			'invalid_answer_at', NOW()
		)
		WHERE id = $1 AND context ->> 'waiting_node_id' = $2
		RETURNING (context ->> 'invalid_answers')::int
	`, execID, node.ID).Scan(&attempts)
	if err == sql.ErrNoRows {
		return // Another answer already moved the flow on.
	}
	if err != nil {
		log.Printf("[BOT] Failed to register invalid answer for execution %s: %v", execID, err)
		return
	}
	if attempts > maxInvalidMenuAnswers {
		log.Printf("[BOT] Not repeating node %s for conversation %s after %d invalid answers", node.ID, conversationID, attempts-1)
		return
	}

	isMenuMessage := getNodeType(node) == "send_buttons" || getNodeType(node) == "send_list"
	if strings.HasPrefix(getNodeType(node), "ask_") || isMenuMessage {
		config := getNodeConfig(node)
		key := "question"
		if isMenuMessage {
			key = "message"
		}
		if text := firstString(config, key); text != "" {
			config[key] = invalidMenuAnswerText + "\n\n" + text
			err = e.executeNode(node, companyID, conversationID, contactID, instanceName, phone)
		} else {
			err = e.sendBotText(companyID, conversationID, instanceName, phone, invalidMenuAnswerText, "text")
		}
	} else {
		err = e.sendBotText(companyID, conversationID, instanceName, phone, invalidMenuAnswerText, "text")
	}
	if err != nil {
		log.Printf("[BOT] Failed to repeat node %s for conversation %s: %v", node.ID, conversationID, err)
	}
}
