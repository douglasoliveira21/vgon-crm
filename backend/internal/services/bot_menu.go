package services

import (
	"database/sql"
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

	byNumber := numberMenuBranches(branches)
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
