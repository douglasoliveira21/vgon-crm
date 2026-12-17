package services

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/evocrm/backend/internal/safe"
	"github.com/evocrm/backend/internal/websocket"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

type BotEngine struct {
	db       *sql.DB
	wsHub    *websocket.Hub
	evo      *EvolutionService
	glpiFlow *GLPIFlowEngine
	// PublicMediaURL signs a link to an uploaded file; set with the routes,
	// which own the signature.
	PublicMediaURL func(string) string
	jobs     *JobQueue
}

func NewBotEngine(db *sql.DB, wsHub *websocket.Hub, evo *EvolutionService) *BotEngine {
	return &BotEngine{db: db, wsHub: wsHub, evo: evo}
}

type botFlowJobPayload struct {
	FlowID         string          `json:"flow_id"`
	TriggerType    string          `json:"trigger_type"`
	CompanyID      string          `json:"company_id"`
	ConversationID string          `json:"conversation_id"`
	ContactID      string          `json:"contact_id"`
	InstanceName   string          `json:"instance_name"`
	Phone          string          `json:"phone"`
	TriggerMessage string          `json:"trigger_message"`
	Nodes          json.RawMessage `json:"nodes"`
	Edges          json.RawMessage `json:"edges"`
	StartNodeID    string          `json:"start_node_id"`
	// ExecutionID ties a continuation (an answer or a finished delay) to the
	// execution it belongs to. Empty on the first run of a flow.
	ExecutionID string `json:"execution_id,omitempty"`
	// PriorRuns is how often StartNodeID had already completed when this job
	// was queued. It tells a retry of this job (skip the node) from a flow
	// that looped back to the node on purpose (run it again).
	PriorRuns int `json:"prior_runs,omitempty"`
}

func (e *BotEngine) EnableDurableJobs(queue *JobQueue) {
	e.jobs = queue
	queue.Register("automation.execute", func(_ context.Context, raw json.RawMessage) error {
		var payload botFlowJobPayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return err
		}
		if payload.FlowID == "" || payload.CompanyID == "" || payload.ConversationID == "" {
			return fmt.Errorf("invalid automation payload")
		}
		e.runFlow(payload)
		return nil
	})
}

func (e *BotEngine) ResumeDurableExecutions() error {
	rows, err := e.db.Query(`
		SELECT flow.id, COALESCE(published.trigger_type, flow.trigger_type), flow.company_id, execution.conversation_id,
		       execution.contact_id, COALESCE(instance.instance_name, ''), COALESCE(contact.phone, ''),
		       COALESCE(published.nodes, flow.nodes), COALESCE(published.edges, flow.edges),
		       COALESCE(execution.context ->> 'current_node_id', ''),
		       GREATEST(0, COALESCE(EXTRACT(EPOCH FROM (execution.context ->> 'resume_at')::timestamptz - NOW()), 0))::float8
		FROM bot_executions execution
		JOIN bot_flows flow ON flow.id = execution.flow_id
		LEFT JOIN bot_flow_versions published
		  ON published.flow_id = flow.id AND published.version = flow.published_version
		LEFT JOIN conversations conversation ON conversation.id = execution.conversation_id
		LEFT JOIN whatsapp_instances instance
		  ON instance.channel_id = conversation.channel_id AND instance.company_id = flow.company_id
		LEFT JOIN contacts contact ON contact.id = execution.contact_id
		WHERE execution.status = 'running'
		  -- A removed contact leaves nobody to go on with.
		  AND execution.conversation_id IS NOT NULL AND execution.contact_id IS NOT NULL
		  AND NOT EXISTS (
			SELECT 1 FROM durable_jobs job
			WHERE job.job_type = 'automation.execute'
			  AND job.status IN ('pending', 'processing')
			  AND job.payload ->> 'execution_id' = execution.id::text
		  )
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var payload botFlowJobPayload
		var remainingSeconds float64
		if err := rows.Scan(&payload.FlowID, &payload.TriggerType, &payload.CompanyID,
			&payload.ConversationID, &payload.ContactID, &payload.InstanceName, &payload.Phone,
			&payload.Nodes, &payload.Edges, &payload.StartNodeID, &remainingSeconds); err != nil {
			log.Printf("[BOT] failed to load an execution to resume: %v", err)
			continue
		}
		e.enqueueFlowAt(payload, time.Now().Add(time.Duration(remainingSeconds*float64(time.Second))))
	}
	return rows.Err()
}

func (e *BotEngine) enqueueFlow(payload botFlowJobPayload) {
	e.enqueueFlowAt(payload, time.Now())
}

func (e *BotEngine) enqueueFlowAt(payload botFlowJobPayload, at time.Time) {
	if payload.ExecutionID != "" {
		payload.PriorRuns = e.completedRuns(payload.ExecutionID, payload.StartNodeID)
	}
	if e.jobs == nil {
		safe.Go("bot-flow", func() {
			time.Sleep(time.Until(at))
			e.runFlow(payload)
		})
		return
	}
	key := payload.FlowID + ":" + payload.ConversationID
	if payload.ExecutionID != "" {
		// A continuation is often queued while the job that led to it is
		// still finishing. Sharing that job's key would attach the new
		// payload to a job about to be marked completed, losing it.
		key = payload.ExecutionID + ":" + uuid.New().String()
	}
	if _, err := e.jobs.Enqueue(payload.CompanyID, "automation.execute", key, payload, at); err != nil {
		log.Printf("[BOT] Failed to enqueue durable execution: %v", err)
		e.finishLatestExecution(payload.FlowID, payload.ConversationID, "error")
	}
}

type BotNode struct {
	ID       string                 `json:"id"`
	Type     string                 `json:"type"`
	Position map[string]float64     `json:"position"`
	Data     map[string]interface{} `json:"data"`
}

type BotEdge struct {
	ID           string `json:"id"`
	Source       string `json:"source"`
	Target       string `json:"target"`
	SourceHandle string `json:"sourceHandle"`
	TargetHandle string `json:"targetHandle"`
	Label        string `json:"label"`
}

func parseBotNodes(raw json.RawMessage) ([]BotNode, error) {
	var nodes []BotNode
	if len(raw) == 0 {
		return nodes, nil
	}
	if err := json.Unmarshal(raw, &nodes); err == nil {
		return nodes, nil
	}

	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return nil, err
	}
	if encoded == "" {
		return nodes, nil
	}
	if err := json.Unmarshal([]byte(encoded), &nodes); err != nil {
		return nil, err
	}
	return nodes, nil
}

func parseBotEdges(raw json.RawMessage) ([]BotEdge, error) {
	var edges []BotEdge
	if len(raw) == 0 {
		return edges, nil
	}
	if err := json.Unmarshal(raw, &edges); err == nil {
		return edges, nil
	}

	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return nil, err
	}
	if encoded == "" {
		return edges, nil
	}
	if err := json.Unmarshal([]byte(encoded), &edges); err != nil {
		return nil, err
	}
	return edges, nil
}

func getNodeType(node BotNode) string {
	if nt, ok := node.Data["nodeType"].(string); ok && nt != "" {
		return nt
	}
	return node.Type
}

func getNodeConfig(node BotNode) map[string]interface{} {
	if config, ok := node.Data["config"].(map[string]interface{}); ok && config != nil {
		return config
	}
	return node.Data
}

func getNumber(value interface{}) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		n, err := v.Float64()
		return n, err == nil
	default:
		return 0, false
	}
}

func getStringValue(value interface{}) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		if v == float64(int64(v)) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case bool:
		return strconv.FormatBool(v)
	default:
		return ""
	}
}

func getStringList(value interface{}) []string {
	switch items := value.(type) {
	case []string:
		return items
	case []interface{}:
		values := make([]string, 0, len(items))
		for _, item := range items {
			if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
				values = append(values, strings.TrimSpace(text))
			}
		}
		return values
	default:
		return nil
	}
}

func toInterfaceList(values []string) []interface{} {
	items := make([]interface{}, 0, len(values))
	for _, value := range values {
		items = append(items, value)
	}
	return items
}

func appendOptionsToMessage(message string, options []string) string {
	if len(options) == 0 {
		return message
	}
	var builder strings.Builder
	builder.WriteString(strings.TrimSpace(message))
	for i, option := range options {
		builder.WriteString(fmt.Sprintf("\n%d. %s", i+1, option))
	}
	return builder.String()
}

func secondsUntilBusinessHours(startTime, endTime string) float64 {
	now := businessNow()
	if withinHours(now, startTime, endTime) {
		return 1
	}
	startHour, startMinute := parseClock(startTime, 8, 0)
	start := time.Date(now.Year(), now.Month(), now.Day(), startHour, startMinute, 0, 0, now.Location())
	if now.Before(start) {
		return start.Sub(now).Seconds()
	}
	next := start.Add(24 * time.Hour)
	return next.Sub(now).Seconds()
}

func parseClock(value string, defaultHour, defaultMinute int) (int, int) {
	parts := strings.Split(strings.TrimSpace(value), ":")
	if len(parts) != 2 {
		return defaultHour, defaultMinute
	}
	var hour, minute int
	if _, err := fmt.Sscanf(parts[0]+":"+parts[1], "%d:%d", &hour, &minute); err != nil {
		return defaultHour, defaultMinute
	}
	if hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return defaultHour, defaultMinute
	}
	return hour, minute
}

func isWithinBusinessHours(startTime, endTime string) bool {
	return withinHours(businessNow(), startTime, endTime)
}

// withinHours accepts shifts that cross midnight, such as 22:00 to 06:00. The
// same time twice means open around the clock.
func withinHours(now time.Time, startTime, endTime string) bool {
	startHour, startMinute := parseClock(startTime, 8, 0)
	endHour, endMinute := parseClock(endTime, 18, 0)
	start, end := startHour*60+startMinute, endHour*60+endMinute
	minute := now.Hour()*60 + now.Minute()
	if start < end {
		return minute >= start && minute < end
	}
	return minute >= start || minute < end
}

func normalizeTriggerType(triggerType string) string {
	if strings.HasPrefix(triggerType, "trigger_") {
		return triggerType
	}
	switch triggerType {
	case "new_conversation", "keyword", "off_hours", "tag_added", "client_inactivity":
		return "trigger_" + triggerType
	default:
		return triggerType
	}
}

// FlowNodeWaits tells whether a stored block pauses the flow until the customer
// answers, so a path returning to it is not an endless loop.
func FlowNodeWaits(raw map[string]interface{}) bool {
	var node BotNode
	node.Type, _ = raw["type"].(string)
	node.Data, _ = raw["data"].(map[string]interface{})
	return nodeWaitsForResponse(node) || nodeWaitsForExternalCompletion(node)
}

func nodeWaitsForResponse(node BotNode) bool {
	switch getNodeType(node) {
	case "ask_question", "ask_text", "ask_options", "ask_email", "ask_phone", "buttons", "send_buttons", "send_list", "list_options", "wait_response":
		return true
	default:
		return false
	}
}

func shouldExecuteFlowNode(alreadyCompleted, resumedFromResponse bool, step int) bool {
	if !alreadyCompleted {
		return true
	}
	// The first node of a resumed job may already be complete when a durable
	// job is retried. Nodes reached afterwards are intentional graph traversal
	// and must run again when a validation branch loops back to the prompt.
	return resumedFromResponse && step > 1
}

func nodeWaitsForExternalCompletion(node BotNode) bool {
	switch getNodeType(node) {
	case "glpi_open_ticket", "glpi_check_status", "glpi_check_cnpj":
		return true
	default:
		return false
	}
}

func getTriggerConfigString(nodes []BotNode, triggerType, key string) string {
	triggerType = normalizeTriggerType(triggerType)
	for _, node := range nodes {
		if getNodeType(node) != triggerType {
			continue
		}
		if value, ok := getNodeConfig(node)[key].(string); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func getTriggerConfigInt(nodes []BotNode, triggerType, key string, fallback int) int {
	triggerType = normalizeTriggerType(triggerType)
	for _, node := range nodes {
		if getNodeType(node) != triggerType {
			continue
		}
		value := getNodeConfig(node)[key]
		if n, ok := getNumber(value); ok && n > 0 {
			return int(n)
		}
		if text := getStringValue(value); text != "" {
			parsed, err := strconv.Atoi(text)
			if err == nil && parsed > 0 {
				return parsed
			}
		}
	}
	return fallback
}

func triggerMatchesChannel(nodes []BotNode, channelID string, channelType func() string) bool {
	configuredChannelID := getTriggerConfigString(nodes, "trigger_inbox_message", "channel_id")
	if configuredChannelID == "" {
		wanted := getTriggerConfigString(nodes, "trigger_inbox_message", "channel_type")
		return wanted == "" || wanted == "any" || wanted == channelType()
	}
	return channelID != "" && configuredChannelID == channelID
}

func buildNextNodeMap(edges []BotEdge) map[string]string {
	sort.SliceStable(edges, func(i, j int) bool {
		if edges[i].Source != edges[j].Source {
			return edges[i].Source < edges[j].Source
		}
		if edges[i].SourceHandle != edges[j].SourceHandle {
			return edges[i].SourceHandle < edges[j].SourceHandle
		}
		if edges[i].Label != edges[j].Label {
			return edges[i].Label < edges[j].Label
		}
		return edges[i].ID < edges[j].ID
	})

	nextBySource := make(map[string]string, len(edges))
	for _, edge := range edges {
		if edge.Source == "" || edge.Target == "" {
			continue
		}
		if _, exists := nextBySource[edge.Source]; !exists {
			nextBySource[edge.Source] = edge.Target
		}
	}
	return nextBySource
}

func buildOutgoingEdges(edges []BotEdge) map[string][]BotEdge {
	sort.SliceStable(edges, func(i, j int) bool {
		if edges[i].Source != edges[j].Source {
			return edges[i].Source < edges[j].Source
		}
		if edges[i].SourceHandle != edges[j].SourceHandle {
			return edges[i].SourceHandle < edges[j].SourceHandle
		}
		if edges[i].Label != edges[j].Label {
			return edges[i].Label < edges[j].Label
		}
		return edges[i].ID < edges[j].ID
	})

	outgoing := map[string][]BotEdge{}
	for _, edge := range edges {
		if edge.Source == "" || edge.Target == "" {
			continue
		}
		outgoing[edge.Source] = append(outgoing[edge.Source], edge)
	}
	return outgoing
}

func chooseNextNodeID(node BotNode, outgoing []BotEdge, conditionResult *bool, nodesByID map[string]BotNode) string {
	if len(outgoing) == 0 {
		return ""
	}
	if conditionResult == nil || len(outgoing) == 1 {
		return outgoing[0].Target
	}

	trueTokens := []string{"true", "then", "sim", "entao", "então", "yes", "verdadeiro", "verdadeira"}
	falseTokens := []string{"false", "else", "nao", "não", "senao", "senão", "no", "falso", "falsa"}

	preferred, opposite := trueTokens, falseTokens
	if !*conditionResult {
		preferred, opposite = falseTokens, trueTokens
	}

	// 1. Match only against explicit edge metadata (handle/label), NEVER the edge ID.
	// Auto-generated IDs (e.g. "edge_1719776001234") contain arbitrary digits/letters
	// that would falsely match short tokens and always return the first edge.
	for _, edge := range outgoing {
		if edgeMetaMatches(edge, preferred) {
			log.Printf("[BOT] condition %s -> %v routed by label to %s", node.ID, *conditionResult, edge.Target)
			return edge.Target
		}
	}

	// 2. If the opposite branch is explicitly labeled, take any edge that is NOT the opposite.
	for _, edge := range outgoing {
		if edgeMetaMatches(edge, opposite) {
			for _, candidate := range outgoing {
				if !edgeMetaMatches(candidate, opposite) {
					log.Printf("[BOT] condition %s -> %v routed by opposite-label to %s", node.ID, *conditionResult, candidate.Target)
					return candidate.Target
				}
			}
			break
		}
	}

	// 3. Geometry: in a tree layout the ENTÃO (true) branch continues to the SIDE
	// while the SENÃO (false) branch drops DOWN. This is independent of creation
	// order and of edge labels, so it also fixes older flows.
	if targetID := chooseConditionTargetByGeometry(node, outgoing, *conditionResult, nodesByID); targetID != "" {
		log.Printf("[BOT] condition %s -> %v routed by geometry to %s", node.ID, *conditionResult, targetID)
		return targetID
	}

	// 4. Fall back to output order, matching the builder convention:
	// Saída 1 (primeira aresta) = ENTÃO (verdadeiro), Saída 2 (última) = SENÃO (falso).
	if *conditionResult {
		log.Printf("[BOT] condition %s -> true routed by order to %s", node.ID, outgoing[0].Target)
		return outgoing[0].Target
	}
	log.Printf("[BOT] condition %s -> false routed by order to %s", node.ID, outgoing[len(outgoing)-1].Target)
	return outgoing[len(outgoing)-1].Target
}

// chooseNextNodeIDForExternalResult picks the outgoing edge after an external
// node (e.g. a GLPI block) resumes. For the dedicated CNPJ-check block the
// result carries whether the customer was found so the flow can branch:
//   - "glpi_cnpj_found[:...]"      -> edge whose handle/label marks the found/yes branch
//   - "glpi_cnpj_not_found[:...]"  -> edge whose handle/label marks the not-found/no branch
//
// When the node has a single output (or no result-specific branch is labeled)
// it falls back to the default first-edge behavior.
func chooseNextNodeIDForExternalResult(node BotNode, outgoing []BotEdge, resultMessage string, nodesByID map[string]BotNode) string {
	if len(outgoing) == 0 {
		return ""
	}
	if len(outgoing) == 1 {
		return outgoing[0].Target
	}

	// Note: "encontrado" is a substring of "nao_encontrado", so the not-found
	// tokens are checked/excluded first to keep the two branches unambiguous.
	notFoundTokens := []string{"not_found", "notfound", "nao_encontrado", "não_encontrado", "nao encontrado", "não encontrado", "senao", "senão", "false", " no", "nao ", "não "}
	foundTokens := []string{"found", "encontrado", "cliente", "yes", "sim", "true", "entao", "então"}

	result := strings.ToLower(strings.TrimSpace(resultMessage))
	switch {
	case strings.HasPrefix(result, "glpi_cnpj_not_found"):
		if target := routeExternalBranch(outgoing, notFoundTokens, nil); target != "" {
			return target
		}
	case strings.HasPrefix(result, "glpi_cnpj_found"):
		// Exclude not-found edges so "nao_encontrado" is never mistaken for the
		// "encontrado" branch via substring matching.
		if target := routeExternalBranch(outgoing, foundTokens, notFoundTokens); target != "" {
			return target
		}
	}

	// Default: preserve legacy behavior (first edge).
	return chooseNextNodeID(node, outgoing, nil, nodesByID)
}

// routeExternalBranch returns the target of the first edge whose handle/label
// metadata matches one of the include tokens and matches none of the exclude
// tokens, or "" when none qualify.
func routeExternalBranch(outgoing []BotEdge, includeTokens, excludeTokens []string) string {
	for _, edge := range outgoing {
		if len(excludeTokens) > 0 && edgeMetaMatches(edge, excludeTokens) {
			continue
		}
		if edgeMetaMatches(edge, includeTokens) {
			return edge.Target
		}
	}
	return ""
}

// chooseConditionTargetByGeometry distinguishes the ENTÃO/SENÃO branches of a
// condition using the position of the target nodes. The branch whose target is
// positioned more "downward than sideways" is treated as the SENÃO (false)
// branch; the other is the ENTÃO (true) branch. Returns "" when the two targets
// are not clearly separable so the caller can fall back to another heuristic.
func chooseConditionTargetByGeometry(node BotNode, outgoing []BotEdge, conditionResult bool, nodesByID map[string]BotNode) string {
	if len(outgoing) < 2 || len(nodesByID) == 0 {
		return ""
	}
	type candidate struct {
		target    string
		downScore float64
	}
	candidates := make([]candidate, 0, len(outgoing))
	for _, edge := range outgoing {
		target, ok := nodesByID[edge.Target]
		if !ok {
			continue
		}
		dx := target.Position["x"] - node.Position["x"]
		dy := target.Position["y"] - node.Position["y"]
		// Higher score = more downward relative to horizontal displacement.
		candidates = append(candidates, candidate{target: edge.Target, downScore: dy - dx})
	}
	if len(candidates) < 2 {
		return ""
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].downScore < candidates[j].downScore
	})
	trueTarget := candidates[0].target                  // least downward -> continues to the side
	falseTarget := candidates[len(candidates)-1].target // most downward -> drops down
	// Require a meaningful separation before trusting geometry.
	if math.Abs(candidates[len(candidates)-1].downScore-candidates[0].downScore) < 1 {
		return ""
	}
	if conditionResult {
		return trueTarget
	}
	return falseTarget
}

// edgeMetaMatches reports whether an edge's semantic metadata (source/target handle
// or label) contains one of the given tokens. It intentionally ignores edge.ID.
func edgeMetaMatches(edge BotEdge, tokens []string) bool {
	for _, meta := range []string{edge.SourceHandle, edge.TargetHandle, edge.Label} {
		meta = strings.ToLower(strings.TrimSpace(meta))
		if meta == "" {
			continue
		}
		for _, token := range tokens {
			if strings.Contains(meta, token) {
				return true
			}
		}
	}
	return false
}

// stripSymbolEdges trims leading/trailing punctuation and formatting symbols
// (WhatsApp bold markers like "*1*", trailing punctuation like "1.", "1)",
// quotes, etc.) without touching interior characters — so "quero o produto 1"
// is correctly left alone (not mistaken for choosing menu option 1), while
// "*1*", " 1.", "(1)" all resolve to the bare option number.
func stripSymbolEdges(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
}

// stripMessageSignature drops a leading "*Name - (Setor):*" line.
//
// Some WhatsApp setups (shared-inbox and signature extensions) prefix every
// message with the sender's name in bold on its own line, so a customer
// typing "1" arrives as "*Fulano - (Setor):*\n1". Matching the whole text
// against the menu options never succeeded for those contacts, and the flow
// kept answering "não entendi" no matter what they typed. Only a first line
// that is entirely bold and ends in a colon is treated as a signature, and
// only when something else follows it.
func stripMessageSignature(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(lines) < 2 {
		return s
	}
	first := strings.TrimSpace(lines[0])
	if strings.HasPrefix(first, "*") && (strings.HasSuffix(first, ":*") || strings.HasSuffix(first, "*:")) {
		if rest := strings.TrimSpace(strings.Join(lines[1:], "\n")); rest != "" {
			return rest
		}
	}
	return s
}

func findStartNode(nodes []BotNode, edges []BotEdge, triggerType string) *BotNode {
	triggerType = normalizeTriggerType(triggerType)
	incoming := map[string]bool{}
	for _, edge := range edges {
		if edge.Target != "" {
			incoming[edge.Target] = true
		}
	}

	for i := range nodes {
		if getNodeType(nodes[i]) == triggerType {
			return &nodes[i]
		}
	}
	for i := range nodes {
		if strings.HasPrefix(getNodeType(nodes[i]), "trigger") {
			return &nodes[i]
		}
	}
	for i := range nodes {
		if !incoming[nodes[i].ID] {
			return &nodes[i]
		}
	}
	return &nodes[0]
}

// findNextNodeByPosition continues flows whose blocks were placed in sequence
// but never connected. A block that already has an incoming connection belongs
// to some branch and is never picked: jumping to it when another branch ends
// would send the contact the messages of an option they did not choose.
func findNextNodeByPosition(current BotNode, nodes []BotNode, edges []BotEdge, visited map[string]bool) *BotNode {
	connected := make(map[string]bool, len(edges))
	for _, edge := range edges {
		connected[edge.Target] = true
	}
	currentX := current.Position["x"]
	currentY := current.Position["y"]
	bestScore := 1.0e18
	var best *BotNode

	for i := range nodes {
		candidate := nodes[i]
		if candidate.ID == current.ID || visited[candidate.ID] || connected[candidate.ID] || strings.HasPrefix(getNodeType(candidate), "trigger") {
			continue
		}

		dx := candidate.Position["x"] - currentX
		dy := candidate.Position["y"] - currentY
		score := dx*dx + dy*dy
		if dx < -40 {
			score += 1000000
		}
		if score < bestScore {
			bestScore = score
			best = &nodes[i]
		}
	}

	return best
}

// TriggerBot checks if any bot flow should be triggered for a new message
func (e *BotEngine) TriggerBot(companyID, conversationID, contactID, channelID, message, instanceName, phone string) {
	if CompanySuspended(e.db, companyID) {
		return
	}
	if e.conversationHasHumanOwner(companyID, conversationID) {
		// A contact message means the client is no longer the one we're
		// waiting on. Without this, a flow already running in the background
		// (e.g. a "client inactivity" flow mid-way through closing the
		// conversation) never learns the client replied — it isn't resumed
		// here since we're bailing out early for human attendance — and can
		// go on to close the conversation right after the client answered,
		// simply because nothing ever paused it.
		if err := pauseConversationAutomationState(e.db, conversationID); err != nil {
			log.Printf("[BOT] failed to pause automation for conversation %s after contact reply: %v", conversationID, err)
		}
		log.Printf("[BOT] Skipping automation for conversation %s because it is assigned to human attendance", conversationID)
		return
	}

	message = normalizeBotInput(message)

	if e.resumeWaitingExecution(companyID, conversationID, contactID, instanceName, phone, message) {
		return
	}

	// Find active flows for this company
	rows, err := e.db.Query(`
		SELECT flow.id, COALESCE(published.trigger_type, flow.trigger_type),
		       COALESCE(published.trigger_value, flow.trigger_value),
		       COALESCE(published.nodes, flow.nodes), COALESCE(published.edges, flow.edges),
		       COALESCE(published.priority, flow.priority),
		       COALESCE(published.stop_on_match, flow.stop_on_match)
		FROM bot_flows flow
		LEFT JOIN bot_flow_versions published
		  ON published.flow_id = flow.id AND published.version = flow.published_version
		WHERE flow.company_id = $1 AND flow.is_active = true
		ORDER BY COALESCE(published.priority, flow.priority) DESC, flow.created_at ASC
	`, companyID)
	if err != nil {
		return
	}
	defer rows.Close()

	for rows.Next() {
		var flowID, triggerType string
		var triggerValue *string
		var priority int
		var stopOnMatch bool
		var nodesJSON, edgesJSON json.RawMessage

		if err := rows.Scan(&flowID, &triggerType, &triggerValue, &nodesJSON, &edgesJSON, &priority, &stopOnMatch); err != nil {
			continue
		}

		nodes, err := parseBotNodes(nodesJSON)
		if err != nil || len(nodes) == 0 {
			log.Printf("[BOT] Failed to parse nodes for flow %s: %v", flowID, err)
			continue
		}

		// Check if this flow should trigger
		shouldTrigger := false

		switch triggerType {
		case "new_conversation", "trigger_new_conversation":
			// Check if this is the first message in conversation
			var msgCount int
			e.db.QueryRow("SELECT COUNT(*) FROM messages WHERE conversation_id = $1 AND metadata ->> 'campaign_id' IS NULL", conversationID).Scan(&msgCount)
			shouldTrigger = msgCount <= 1 || e.firstMessagesTogether("conversation_id", conversationID)

		case "keyword", "trigger_keyword":
			keywordsValue := ""
			if triggerValue != nil {
				keywordsValue = *triggerValue
			}
			if keywordsValue == "" {
				keywordsValue = getTriggerConfigString(nodes, "trigger_keyword", "keywords")
			}
			shouldTrigger = keywordsMatch(keywordsValue, message)

		case "off_hours", "trigger_off_hours":
			startTime := getTriggerConfigString(nodes, "trigger_off_hours", "start_time")
			endTime := getTriggerConfigString(nodes, "trigger_off_hours", "end_time")
			shouldTrigger = !isWithinBusinessHours(startTime, endTime)

		case "trigger_inbox_message":
			shouldTrigger = triggerMatchesChannel(nodes, channelID, func() string {
				return e.conversationChannelType(companyID, conversationID)
			})

		case "trigger_contact_created":
			shouldTrigger = e.isFirstMessageOfContact(companyID, contactID)

		case "trigger_campaign_replied":
			shouldTrigger = e.campaignReplyMatches(nodes, contactID)
		}

		if shouldTrigger {
			if !e.reserveExecution(flowID, conversationID, contactID, false) {
				continue
			}

			log.Printf("[BOT] Triggering flow %s (%s) with priority %d for conversation %s", flowID, triggerType, priority, conversationID)
			e.enqueueFlow(botFlowJobPayload{
				FlowID: flowID, TriggerType: triggerType, CompanyID: companyID,
				ConversationID: conversationID, ContactID: contactID, InstanceName: instanceName,
				Phone: phone, TriggerMessage: message, Nodes: nodesJSON, Edges: edgesJSON,
			})
			if stopOnMatch {
				return
			}
		}
	}
}

// TriggerConversationClosed fires bot flows configured with the "conversation
// closed" trigger. It is intended to run after an agent manually resolves a
// conversation (via the /close endpoint), so a farewell/closing flow can run.
// Bot-driven closes (the action_close_conversation node) update the conversation
// directly and do NOT pass through here, which avoids re-trigger loops.
func (e *BotEngine) TriggerConversationClosed(companyID, conversationID string) {
	e.startFlowsFor(companyID, conversationID, []string{"conversation_closed", "trigger_conversation_closed"}, nil)
}

func (e *BotEngine) StartClientInactivityMonitor() {
	ticker := time.NewTicker(1 * time.Minute)
	go func() {
		safe.Run("client-inactivity", e.TriggerClientInactivityFlows)
		for range ticker.C {
			safe.Run("client-inactivity", e.TriggerClientInactivityFlows)
		}
	}()
}

func (e *BotEngine) TriggerClientInactivityFlows() {
	rows, err := e.db.Query(`
		SELECT flow.id, flow.company_id::text, COALESCE(published.trigger_type, flow.trigger_type),
		       COALESCE(published.trigger_value, flow.trigger_value),
		       COALESCE(published.nodes, flow.nodes), COALESCE(published.edges, flow.edges),
		       COALESCE(published.priority, flow.priority),
		       COALESCE(published.stop_on_match, flow.stop_on_match)
		FROM bot_flows flow
		LEFT JOIN bot_flow_versions published
		  ON published.flow_id = flow.id AND published.version = flow.published_version
		WHERE flow.is_active = true
			AND EXISTS (SELECT 1 FROM companies co WHERE co.id = flow.company_id AND co.is_active)
			AND COALESCE(published.trigger_type, flow.trigger_type) IN ('client_inactivity', 'trigger_client_inactivity', 'no_response', 'trigger_no_response')
		ORDER BY COALESCE(published.priority, flow.priority) DESC, flow.created_at ASC
	`)
	if err != nil {
		log.Printf("[BOT] Failed to query client inactivity flows: %v", err)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var flowID, companyID, triggerType string
		var triggerValue *string
		var priority int
		var stopOnMatch bool
		var nodesJSON, edgesJSON json.RawMessage
		if err := rows.Scan(&flowID, &companyID, &triggerType, &triggerValue, &nodesJSON, &edgesJSON, &priority, &stopOnMatch); err != nil {
			continue
		}

		nodes, err := parseBotNodes(nodesJSON)
		if err != nil || len(nodes) == 0 {
			continue
		}
		inactivityMinutes := getTriggerConfigInt(nodes, triggerType, "inactivity_minutes", 0)
		if inactivityMinutes <= 0 {
			inactivityMinutes = getTriggerConfigInt(nodes, triggerType, "timeout_minutes", 30)
		}
		if triggerValue != nil && strings.TrimSpace(*triggerValue) != "" {
			if parsed, err := strconv.Atoi(strings.TrimSpace(*triggerValue)); err == nil && parsed > 0 {
				inactivityMinutes = parsed
			}
		}
		channelID := getTriggerConfigString(nodes, triggerType, "channel_id")

		conversations, err := e.findClientInactiveConversations(companyID, flowID, channelID, inactivityMinutes)
		if err != nil {
			log.Printf("[BOT] Failed to find client inactive conversations for flow %s: %v", flowID, err)
			continue
		}

		for _, conv := range conversations {
			if !e.reserveExecution(flowID, conv.conversationID, conv.contactID, true) {
				continue
			}
			log.Printf("[BOT] Triggering client inactivity flow %s priority %d for conversation %s", flowID, priority, conv.conversationID)
			e.enqueueFlow(botFlowJobPayload{
				FlowID: flowID, TriggerType: triggerType, CompanyID: companyID,
				ConversationID: conv.conversationID, ContactID: conv.contactID,
				InstanceName: conv.instanceName, Phone: conv.phone, Nodes: nodesJSON, Edges: edgesJSON,
			})
		}
	}
}

type inactiveConversation struct {
	conversationID string
	contactID      string
	channelID      string
	phone          string
	instanceName   string
}

func (e *BotEngine) findClientInactiveConversations(companyID, flowID, channelID string, inactivityMinutes int) ([]inactiveConversation, error) {
	if inactivityMinutes <= 0 {
		inactivityMinutes = 30
	}
	rows, err := e.db.Query(`
		SELECT c.id::text,
		       COALESCE(c.contact_id::text, ''),
		       COALESCE(c.channel_id::text, ''),
		       COALESCE(ct.phone, ''),
		       COALESCE(wi.instance_name, '')
		FROM conversations c
		JOIN LATERAL (
			SELECT m.sender_type, m.created_at
			FROM messages m
			WHERE m.conversation_id = c.id
				AND m.company_id = c.company_id
				AND COALESCE(m.is_private, false) = false
				AND m.metadata ->> 'campaign_id' IS NULL
				AND (m.sender_type = 'contact' OR COALESCE(m.status, '') NOT IN ('failed', 'error', 'pending', 'sending'))
			ORDER BY m.created_at DESC
			LIMIT 1
		) last_message ON true
		LEFT JOIN contacts ct ON ct.id = c.contact_id
		LEFT JOIN whatsapp_instances wi ON wi.channel_id = c.channel_id AND wi.company_id = c.company_id
		WHERE c.company_id = $1
			AND c.status IN ('open', 'pending', 'in_progress')
			AND c.contact_id IS NOT NULL
			-- Human-owned conversations are waiting on the client only after
			-- a public reply from an attendant. Bot queue notices and private
			-- notes must never start the customer's inactivity countdown.
			AND (
				(c.assigned_to IS NULL AND c.team_id IS NULL)
				OR last_message.sender_type = 'user'
			)
			AND last_message.sender_type IN ('user', 'bot')
			AND last_message.created_at <= NOW() - ($2::int * INTERVAL '1 minute')
			AND ($3 = '' OR c.channel_id::text = $3)
			AND NOT EXISTS (
				SELECT 1
				FROM bot_executions be
				WHERE be.flow_id = $4
					AND be.conversation_id = c.id
					-- Once per silence: the reminder it sends is not a new message.
					AND be.started_at >= COALESCE((
						SELECT MAX(m.created_at) FROM messages m
						WHERE m.conversation_id = c.id AND m.sender_type <> 'bot' AND COALESCE(m.is_private, false) = false
					), '-infinity')
			)
		ORDER BY last_message.created_at ASC
		LIMIT 50
	`, companyID, inactivityMinutes, channelID, flowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	conversations := []inactiveConversation{}
	for rows.Next() {
		var conv inactiveConversation
		if err := rows.Scan(&conv.conversationID, &conv.contactID, &conv.channelID, &conv.phone, &conv.instanceName); err != nil {
			continue
		}
		conversations = append(conversations, conv)
	}
	return conversations, rows.Err()
}

func (e *BotEngine) conversationHasHumanOwner(companyID, conversationID string) bool {
	var hasOwner bool
	err := e.db.QueryRow(`
		SELECT assigned_to IS NOT NULL OR team_id IS NOT NULL OR EXISTS (
			-- Someone is answering from the phone.
			SELECT 1 FROM messages m
			WHERE m.conversation_id = conversations.id AND m.sender_type = 'user'
			  AND m.metadata ->> 'from_phone' = 'true' AND m.created_at > NOW() - INTERVAL '24 hours'
		)
		FROM conversations
		WHERE id = $1 AND company_id = $2 AND status != 'resolved'
	`, conversationID, companyID).Scan(&hasOwner)
	return err == nil && hasOwner
}

// executeFlow runs a bot flow
func (e *BotEngine) runFlow(payload botFlowJobPayload) {
	flowID, triggerType := payload.FlowID, payload.TriggerType
	companyID, conversationID, contactID := payload.CompanyID, payload.ConversationID, payload.ContactID
	instanceName, phone, triggerMessage := payload.InstanceName, payload.Phone, payload.TriggerMessage
	nodesJSON, edgesJSON, startNodeID := payload.Nodes, payload.Edges, payload.StartNodeID

	nodes, err := parseBotNodes(nodesJSON)
	if err != nil {
		log.Printf("[BOT] Failed to parse nodes for flow %s: %v", flowID, err)
		e.finishLatestExecution(flowID, conversationID, "error")
		return
	}
	if len(nodes) == 0 {
		e.finishLatestExecution(flowID, conversationID, "completed")
		return
	}

	edges, err := parseBotEdges(edgesJSON)
	if err != nil {
		log.Printf("[BOT] Failed to parse edges for flow %s: %v", flowID, err)
	}

	var execID string
	err = e.db.QueryRow(`
		SELECT id
		FROM bot_executions
		WHERE flow_id = $1 AND conversation_id = $2 AND status = 'running'
		  AND ($3 = '' OR id::text = $3)
		ORDER BY started_at DESC
		LIMIT 1
	`, flowID, conversationID, payload.ExecutionID).Scan(&execID)
	if err != nil {
		log.Printf("[BOT] Missing running execution for flow %s conversation %s", flowID, conversationID)
		return
	}

	instanceName = e.resolveConversationInstance(companyID, conversationID, instanceName)

	log.Printf("[BOT] Starting flow %s for conversation %s", flowID, conversationID)

	nodesByID := make(map[string]BotNode, len(nodes))
	for _, node := range nodes {
		nodesByID[node.ID] = node
	}

	outgoingBySource := buildOutgoingEdges(edges)

	current := findStartNode(nodes, edges, triggerType)
	if startNodeID != "" {
		if node, ok := nodesByID[startNodeID]; ok {
			current = &node
		} else {
			log.Printf("[BOT] Flow %s cannot resume at missing node %s", flowID, startNodeID)
			e.markExecutionError(execID, startNodeID, fmt.Errorf("resume node not found"))
			e.addBotExecutionNote(companyID, conversationID, flowChangedNote)
			return
		}
	}
	visited := map[string]bool{}
	steps := 0
	maxSteps := len(nodes) + len(edges) + 5
	if maxSteps > 500 {
		maxSteps = 500 // Absolute safety limit
	}

	for current != nil && steps < maxSteps {
		steps++
		node := *current
		if visited[node.ID] {
			log.Printf("[BOT] Stopping flow %s because node %s would repeat", flowID, node.ID)
			break
		}
		visited[node.ID] = true

		// Check if bot was paused (human took over)
		var status string
		e.db.QueryRow("SELECT status FROM bot_executions WHERE id = $1", execID).Scan(&status)
		if status != "running" {
			log.Printf("[BOT] Flow %s stopped (status: %s)", flowID, status)
			return
		}

		conditionResult := e.evaluateCondition(node, companyID, conversationID, contactID, triggerMessage)

		priorRuns := 0
		if steps == 1 {
			priorRuns = payload.PriorRuns
		}
		alreadyCompleted := e.completedRuns(execID, node.ID) > priorRuns
		if shouldExecuteFlowNode(alreadyCompleted, startNodeID != "", steps) {
			if delay, timed := nodeDelayDuration(node); timed && delay > maxInlineDelay {
				nextID := chooseNextNodeID(node, outgoingBySource[node.ID], nil, nodesByID)
				if nextID == "" {
					if nextNode := findNextNodeByPosition(node, nodes, edges, visited); nextNode != nil {
						nextID = nextNode.ID
					}
				}
				if nextID == "" {
					break
				}
				e.recordExecutionEvent(execID, node.ID, "node_started", "running", nil)
				if err := e.scheduleContinuation(payload, execID, nextID, delay); err != nil {
					e.markExecutionError(execID, node.ID, err)
					return
				}
				e.recordExecutionEvent(execID, node.ID, "node_finished", "completed", nil)
				return
			}
			e.recordExecutionEvent(execID, node.ID, "node_started", "running", nil)
			err := e.executeNode(node, companyID, conversationID, contactID, instanceName, phone)
			if err != nil {
				e.recordExecutionEvent(execID, node.ID, "node_finished", "error", err)
				log.Printf("[BOT] Error executing node %s: %v", node.ID, err)
				e.markExecutionError(execID, node.ID, err)
				e.addBotExecutionNote(companyID, conversationID, fmt.Sprintf("Falha no envio da automacao no bloco %s: %v", getNodeType(node), err))
				return
			}
			e.recordExecutionEvent(execID, node.ID, "node_finished", "completed", nil)
		}

		if nodeWaitsForExternalCompletion(node) {
			e.recordExecutionEvent(execID, node.ID, "execution_waiting", "external_wait", nil)
			e.markExecutionExternalWait(execID, node.ID)
			log.Printf("[BOT] Flow %s waiting for external completion at node %s", flowID, node.ID)
			return
		}

		if nodeWaitsForResponse(node) {
			e.recordExecutionEvent(execID, node.ID, "execution_waiting", "waiting", nil)
			e.markExecutionWaiting(execID, node.ID)
			log.Printf("[BOT] Flow %s waiting for response at node %s", flowID, node.ID)
			return
		}

		// Update current node
		e.db.Exec(`
			UPDATE bot_executions
			SET context = COALESCE(context, '{}'::jsonb) || jsonb_build_object('current_node_id', $1::text)
			WHERE id = $2
		`, node.ID, execID)

		nextID := chooseNextNodeID(node, outgoingBySource[node.ID], conditionResult, nodesByID)
		if nextID == "" {
			nextNode := findNextNodeByPosition(node, nodes, edges, visited)
			if nextNode == nil {
				break
			}
			log.Printf("[BOT] Flow %s using position fallback from node %s to node %s", flowID, node.ID, nextNode.ID)
			current = nextNode
			pauseBeforeNode(*current)
			continue
		}
		nextNode, ok := nodesByID[nextID]
		if !ok {
			log.Printf("[BOT] Flow %s points to missing node %s", flowID, nextID)
			break
		}
		current = &nextNode
		pauseBeforeNode(*current)
	}

	// Mark execution as completed
	e.db.Exec("UPDATE bot_executions SET status = 'completed', completed_at = NOW() WHERE id = $1 AND status = 'running'", execID)
	e.recordExecutionEvent(execID, "", "execution_finished", "completed", nil)
	log.Printf("[BOT] Flow %s completed for conversation %s", flowID, conversationID)
}

// pauseBeforeNode spaces out consecutive messages. It never delays a
// wait_response node: an answer that arrives before the execution is marked
// as waiting has nothing to resume and is lost.
func pauseBeforeNode(node BotNode) {
	if getNodeType(node) == "wait_response" {
		return
	}
	time.Sleep(1 * time.Second)
}

func (e *BotEngine) resumeWaitingExecution(companyID, conversationID, contactID, instanceName, phone, message string) bool {
	var execID, flowID, triggerType, waitingNodeID, executionConversationID string
	var nodesJSON, edgesJSON json.RawMessage
	err := e.db.QueryRow(`
		SELECT be.id, bf.id, COALESCE(published.trigger_type, bf.trigger_type),
		       COALESCE(published.nodes, bf.nodes), COALESCE(published.edges, bf.edges),
		       COALESCE(be.context ->> 'waiting_node_id', ''), be.conversation_id::text
		FROM bot_executions be
		JOIN bot_flows bf ON bf.id = be.flow_id
		LEFT JOIN bot_flow_versions published
		  ON published.flow_id = bf.id AND published.version = bf.published_version
		WHERE be.conversation_id = $1
			AND bf.company_id = $2
			AND (be.status = 'waiting' OR (be.status = 'running' AND COALESCE(be.context ->> 'waiting_node_id', '') <> ''))
			AND bf.is_active = true
		ORDER BY be.started_at DESC
		LIMIT 1
	`, conversationID, companyID).Scan(&execID, &flowID, &triggerType, &nodesJSON, &edgesJSON, &waitingNodeID, &executionConversationID)
	if err != nil || waitingNodeID == "" {
		if err == sql.ErrNoRows {
			log.Printf("[BOT] No waiting execution for conversation %s", conversationID)
			err = e.db.QueryRow(`
				SELECT be.id, bf.id, COALESCE(published.trigger_type, bf.trigger_type),
				       COALESCE(published.nodes, bf.nodes), COALESCE(published.edges, bf.edges),
				       COALESCE(be.context ->> 'waiting_node_id', ''), be.conversation_id::text
				FROM bot_executions be
				JOIN bot_flows bf ON bf.id = be.flow_id
				LEFT JOIN bot_flow_versions published
				  ON published.flow_id = bf.id AND published.version = bf.published_version
				JOIN conversations asked ON asked.id = be.conversation_id
				JOIN conversations current ON current.id = $3
				WHERE be.contact_id = $1
					AND bf.company_id = $2
					-- The answer comes through the number that asked. A closing
					-- survey is only answered for a while: days later, "bom dia"
					-- is a new subject.
					AND asked.channel_id IS NOT DISTINCT FROM current.channel_id
					AND (COALESCE(asked.status, 'open') <> 'resolved' OR be.started_at > NOW() - INTERVAL '12 hours')
					AND (be.status = 'waiting' OR (be.status = 'running' AND COALESCE(be.context ->> 'waiting_node_id', '') <> ''))
					AND bf.is_active = true
				ORDER BY be.started_at DESC
				LIMIT 1
			`, contactID, companyID, conversationID).Scan(&execID, &flowID, &triggerType, &nodesJSON, &edgesJSON, &waitingNodeID, &executionConversationID)
			if err == nil && waitingNodeID != "" && executionConversationID != conversationID {
				log.Printf("[BOT] Resuming waiting execution from conversation %s using response received in conversation %s for contact %s", executionConversationID, conversationID, contactID)
			}
			if err == sql.ErrNoRows {
				log.Printf("[BOT] No waiting execution for contact %s", contactID)
			}
		} else {
			log.Printf("[BOT] Could not load waiting execution for conversation %s: %v", conversationID, err)
		}
		if err != nil || waitingNodeID == "" {
			return false
		}
	}
	if executionConversationID == "" {
		executionConversationID = conversationID
	}
	log.Printf("[BOT] Resuming waiting flow %s for conversation %s with response %q", flowID, executionConversationID, message)

	nodes, err := parseBotNodes(nodesJSON)
	if err != nil {
		e.markExecutionError(execID, waitingNodeID, err)
		return true
	}
	edges, err := parseBotEdges(edgesJSON)
	if err != nil {
		e.markExecutionError(execID, waitingNodeID, err)
		return true
	}

	nodesByID := make(map[string]BotNode, len(nodes))
	for _, node := range nodes {
		nodesByID[node.ID] = node
	}
	waitingNode, ok := nodesByID[waitingNodeID]
	if !ok {
		// The flow was edited meanwhile. The message is still the customer's:
		// it may start the new version instead of getting no answer at all.
		e.markExecutionError(execID, waitingNodeID, fmt.Errorf("waiting node not found"))
		e.addBotExecutionNote(companyID, executionConversationID, flowChangedNote)
		return false
	}

	outgoingBySource := buildOutgoingEdges(edges)
	nextID, understood := chooseNextNodeIDForResponse(waitingNode, outgoingBySource[waitingNode.ID], message)
	if !understood {
		log.Printf("[BOT] Waiting node %s got response %q, which matches no option", waitingNode.ID, message)
		instanceName = e.resolveConversationInstance(companyID, executionConversationID, instanceName)
		e.repeatMenu(execID, waitingNode, companyID, executionConversationID, contactID, instanceName, phone)
		return true
	}
	log.Printf("[BOT] Waiting node %s response %q selected next node %s", waitingNode.ID, message, nextID)
	if nextID == "" {
		e.saveAnswer(execID, waitingNode, message)
		e.db.Exec(`
			UPDATE bot_executions
			SET status = 'completed',
				completed_at = NOW(),
				context = COALESCE(context, '{}'::jsonb) || jsonb_build_object('last_response', $1::text)
			WHERE id = $2
		`, message, execID)
		return true
	}

	claimed, err := e.db.Exec(`
		UPDATE bot_executions
		SET status = 'running',
			context = jsonb_set(
				jsonb_set(
					jsonb_set(COALESCE(context, '{}'::jsonb) - 'invalid_answers' - 'invalid_answer_at', '{last_response}', to_jsonb($1::text), true),
					'{waiting_node_id}', 'null'::jsonb, true
				),
				'{current_node_id}', to_jsonb($2::text), true
			)
		WHERE id = $3 AND context ->> 'waiting_node_id' = $4 AND status IN ('waiting', 'running')
	`, message, nextID, execID, waitingNodeID)
	if err != nil {
		log.Printf("[BOT] Failed to resume waiting execution %s: %v", execID, err)
		return true
	}
	if affected, _ := claimed.RowsAffected(); affected == 0 {
		// Two messages arrived together and the other one already answered.
		return true
	}
	e.saveAnswer(execID, waitingNode, message)

	instanceName = e.resolveConversationInstance(companyID, executionConversationID, instanceName)
	e.enqueueFlow(botFlowJobPayload{
		FlowID: flowID, TriggerType: triggerType, CompanyID: companyID,
		ConversationID: executionConversationID, ContactID: contactID, InstanceName: instanceName,
		Phone: phone, TriggerMessage: message, Nodes: nodesJSON, Edges: edgesJSON, StartNodeID: nextID,
		ExecutionID: execID,
	})
	return true
}

const flowChangedNote = "O fluxo do robô foi alterado enquanto o cliente estava nele, e o atendimento automático parou neste ponto. Confira se ele precisa de ajuda."

func (e *BotEngine) markExecutionError(execID, nodeID string, err error) {
	if execID == "" {
		return
	}
	errMsg := ""
	if err != nil {
		errMsg = err.Error()
	}
	e.db.Exec(`
		UPDATE bot_executions
		SET status = 'error',
			completed_at = NOW(),
			context = COALESCE(context, '{}'::jsonb) || jsonb_build_object('error', $1::text, 'error_node_id', $2::text)
		WHERE id = $3
	`, errMsg, nodeID, execID)
	e.recordExecutionEvent(execID, nodeID, "execution_finished", "error", err)
}

func (e *BotEngine) recordExecutionEvent(execID, nodeID, eventType, status string, eventErr error) {
	if execID == "" {
		return
	}
	errMessage := ""
	if eventErr != nil {
		errMessage = eventErr.Error()
	}
	_, err := e.db.Exec(`
		INSERT INTO bot_execution_events
			(id, execution_id, company_id, node_id, event_type, status, error_message)
		SELECT $1, execution.id, flow.company_id, NULLIF($3, ''), $4, $5, NULLIF($6, '')
		FROM bot_executions execution
		JOIN bot_flows flow ON flow.id = execution.flow_id
		WHERE execution.id = $2
	`, uuid.New().String(), execID, nodeID, eventType, status, errMessage)
	if err != nil {
		log.Printf("[BOT] Failed to record execution event %s: %v", eventType, err)
	}
}

// completedRuns counts how many times a node finished in this execution.
func (e *BotEngine) completedRuns(execID, nodeID string) int {
	var count int
	_ = e.db.QueryRow(`
		SELECT COUNT(*) FROM bot_execution_events
		WHERE execution_id = $1 AND node_id = $2
		  AND event_type = 'node_finished' AND status = 'completed'
	`, execID, nodeID).Scan(&count)
	return count
}

func (e *BotEngine) markExecutionWaiting(execID, nodeID string) {
	if execID == "" {
		return
	}
	result, err := e.db.Exec(`
		UPDATE bot_executions
		SET status = 'waiting',
			context = jsonb_set(
				jsonb_set(COALESCE(context, '{}'::jsonb), '{waiting_node_id}', to_jsonb($1::text), true),
				'{current_node_id}', to_jsonb($1::text), true
			)
		WHERE id = $2 AND status = 'running' -- an attendant may have taken over meanwhile
	`, nodeID, execID)
	if err != nil {
		log.Printf("[BOT] Failed to mark execution %s waiting at node %s: %v", execID, nodeID, err)
		return
	}
	rowsAffected, _ := result.RowsAffected()
	log.Printf("[BOT] Marked execution %s waiting at node %s (%d rows)", execID, nodeID, rowsAffected)
}

func (e *BotEngine) markExecutionExternalWait(execID, nodeID string) {
	if execID == "" {
		return
	}
	result, err := e.db.Exec(`
		UPDATE bot_executions
		SET status = 'external_wait',
			context = jsonb_set(
				jsonb_set(COALESCE(context, '{}'::jsonb), '{external_node_id}', to_jsonb($1::text), true),
				'{current_node_id}', to_jsonb($1::text), true
			)
		WHERE id = $2 AND status = 'running' -- an attendant may have taken over meanwhile
	`, nodeID, execID)
	if err != nil {
		log.Printf("[BOT] Failed to mark execution %s external_wait at node %s: %v", execID, nodeID, err)
		return
	}
	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		// Taken over by an attendant while the question was being sent.
		e.db.Exec("DELETE FROM glpi_flow_states WHERE conversation_id = (SELECT conversation_id FROM bot_executions WHERE id = $1)", execID)
	}
	log.Printf("[BOT] Marked execution %s external_wait at node %s (%d rows)", execID, nodeID, rowsAffected)
}

func (e *BotEngine) ResumeAfterExternalNode(companyID, conversationID, contactID, instanceName, phone, resultMessage string) {
	var execID, flowID, triggerType, externalNodeID string
	var nodesJSON, edgesJSON json.RawMessage
	err := e.db.QueryRow(`
		SELECT be.id, bf.id, COALESCE(published.trigger_type, bf.trigger_type),
		       COALESCE(published.nodes, bf.nodes), COALESCE(published.edges, bf.edges),
		       COALESCE(be.context ->> 'external_node_id', '')
		FROM bot_executions be
		JOIN bot_flows bf ON bf.id = be.flow_id
		LEFT JOIN bot_flow_versions published
		  ON published.flow_id = bf.id AND published.version = bf.published_version
		WHERE be.conversation_id = $1
			AND bf.company_id = $2
			AND be.status = 'external_wait'
			AND bf.is_active = true
		ORDER BY be.started_at DESC
		LIMIT 1
	`, conversationID, companyID).Scan(&execID, &flowID, &triggerType, &nodesJSON, &edgesJSON, &externalNodeID)
	if err != nil || externalNodeID == "" {
		log.Printf("[BOT] No external_wait execution to resume for conversation %s: %v", conversationID, err)
		return
	}

	nodes, err := parseBotNodes(nodesJSON)
	if err != nil {
		e.markExecutionError(execID, externalNodeID, err)
		return
	}
	edges, err := parseBotEdges(edgesJSON)
	if err != nil {
		e.markExecutionError(execID, externalNodeID, err)
		return
	}
	nodesByID := make(map[string]BotNode, len(nodes))
	for _, node := range nodes {
		nodesByID[node.ID] = node
	}
	externalNode, ok := nodesByID[externalNodeID]
	if !ok {
		e.markExecutionError(execID, externalNodeID, fmt.Errorf("external node not found"))
		e.addBotExecutionNote(companyID, conversationID, flowChangedNote)
		return
	}
	outgoingBySource := buildOutgoingEdges(edges)
	nextID := ""
	if resultMessage != returnToMenuResult {
		nextID = chooseNextNodeIDForExternalResult(externalNode, outgoingBySource[externalNodeID], resultMessage, nodesByID)
	}
	if nextID == "" && (resultMessage == returnToMenuResult || resultMessage == "glpi_unavailable") {
		// Nothing was solved: ending here would leave the customer in silence.
		nextID = e.lastMenuNode(companyID, conversationID)
	}
	if nextID == "" {
		e.db.Exec("UPDATE bot_executions SET status = 'completed', completed_at = NOW() WHERE id = $1", execID)
		log.Printf("[BOT] External node %s completed without next node for flow %s", externalNodeID, flowID)
		return
	}

	resumed, err := e.db.Exec(`
		UPDATE bot_executions
		SET status = 'running',
			context = jsonb_set(
				jsonb_set(
					jsonb_set(COALESCE(context, '{}'::jsonb), '{external_result}', to_jsonb($1::text), true),
					'{external_node_id}', 'null'::jsonb, true
				),
				'{current_node_id}', to_jsonb($2::text), true
			)
		WHERE id = $3 AND status = 'external_wait'
	`, resultMessage, nextID, execID)
	if err != nil {
		log.Printf("[BOT] Failed to resume external_wait execution %s: %v", execID, err)
		return
	}
	if affected, _ := resumed.RowsAffected(); affected == 0 {
		return
	}

	instanceName = e.resolveConversationInstance(companyID, conversationID, instanceName)
	log.Printf("[BOT] Resuming flow %s after external node %s at next node %s", flowID, externalNodeID, nextID)
	e.enqueueFlow(botFlowJobPayload{
		FlowID: flowID, TriggerType: triggerType, CompanyID: companyID,
		ConversationID: conversationID, ContactID: contactID, InstanceName: instanceName,
		Phone: phone, TriggerMessage: resultMessage, Nodes: nodesJSON, Edges: edgesJSON, StartNodeID: nextID,
		ExecutionID: execID,
	})
}

func (e *BotEngine) resolveConversationInstance(companyID, conversationID, fallback string) string {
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
			log.Printf("[BOT] Using conversation instance %s instead of stale instance %s for conversation %s", instanceName, fallback, conversationID)
		}
		return instanceName
	}

	fallback = strings.TrimSpace(fallback)
	if fallback == "" {
		return fallback
	}

	var exists bool
	err = e.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1
			FROM whatsapp_instances
			WHERE company_id = $1 AND instance_name = $2
		)
	`, companyID, fallback).Scan(&exists)
	if err == nil && exists {
		return fallback
	}

	log.Printf("[BOT] Instance %s is not registered for company %s", fallback, companyID)
	return fallback
}

// reserveExecution refuses a second flow in a conversation that already has one.
// besideWaiting lets it start beside a flow that is only waiting for the
// customer: the inactivity flows exist for just that moment, and the menu must
// still work if the customer answers after the reminder.
func (e *BotEngine) reserveExecution(flowID, conversationID, contactID string, besideWaiting bool) bool {
	tx, err := e.db.Begin()
	if err != nil {
		log.Printf("[BOT] Failed to start execution transaction: %v", err)
		return false
	}
	defer tx.Rollback()

	// Serializes bot starts per conversation and avoids duplicate executions when webhooks arrive together.
	if _, err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext($1))", conversationID); err != nil {
		log.Printf("[BOT] Failed to acquire execution lock: %v", err)
		return false
	}

	// Whatever waits in a flow that was turned off will never be answered.
	var execCount int
	if err := tx.QueryRow(`
		SELECT COUNT(*)
		FROM bot_executions
		JOIN bot_flows flow ON flow.id = bot_executions.flow_id
		WHERE conversation_id = $1 AND (status = 'running' OR flow.is_active) AND (
			status = 'running'
			OR (NOT $2 AND status = 'waiting')
			OR (NOT $2 AND status = 'external_wait' AND EXISTS (
				SELECT 1 FROM glpi_flow_states state WHERE state.conversation_id = $1
			))
		)
	`, conversationID, besideWaiting).Scan(&execCount); err != nil {
		log.Printf("[BOT] Failed to check running executions: %v", err)
		return false
	}
	if execCount > 0 {
		return false
	}

	execID := uuid.New().String()
	_, err = tx.Exec(`
		INSERT INTO bot_executions (id, flow_id, conversation_id, contact_id, status)
		VALUES ($1, $2, $3, $4, 'running')
	`, execID, flowID, conversationID, contactID)
	if err != nil {
		log.Printf("[BOT] Failed to reserve execution: %v", err)
		return false
	}

	if tx.Commit() != nil {
		return false
	}
	e.recordExecutionEvent(execID, "", "execution_started", "running", nil)
	return true
}

// EndWaitingExecutions frees the customers who were answering a flow that is
// being turned off. Their next message starts over with the active flows.
func EndWaitingExecutions(db *sql.DB, companyID, flowID string) {
	if _, err := db.Exec(`
		DELETE FROM glpi_flow_states state USING bot_executions execution, bot_flows flow
		WHERE execution.conversation_id = state.conversation_id AND execution.status = 'external_wait'
		  AND flow.id = execution.flow_id AND flow.id = $1 AND flow.company_id = $2
	`, flowID, companyID); err != nil {
		log.Printf("[BOT] failed to end GLPI steps of flow %s: %v", flowID, err)
	}
	if _, err := db.Exec(`
		UPDATE bot_executions execution SET status = 'cancelled', completed_at = NOW()
		FROM bot_flows flow
		WHERE flow.id = execution.flow_id AND flow.id = $1 AND flow.company_id = $2
		  AND execution.status IN ('waiting', 'external_wait')
	`, flowID, companyID); err != nil {
		log.Printf("[BOT] failed to end executions of flow %s: %v", flowID, err)
	}
}

func (e *BotEngine) finishLatestExecution(flowID, conversationID, status string) {
	if status == "" {
		status = "completed"
	}
	e.db.Exec(`
		UPDATE bot_executions
		SET status = $1, completed_at = NOW()
		WHERE id = (
			SELECT id
			FROM bot_executions
			WHERE flow_id = $2 AND conversation_id = $3 AND status = 'running'
			ORDER BY started_at DESC
			LIMIT 1
		)
	`, status, flowID, conversationID)
}

func (e *BotEngine) evaluateCondition(node BotNode, companyID, conversationID, contactID, incomingMessage string) *bool {
	nodeType := getNodeType(node)
	if nodeType == "condition_business_hours" {
		config := getNodeConfig(node)
		startTime, _ := config["start_time"].(string)
		endTime, _ := config["end_time"].(string)
		result := isWithinBusinessHours(startTime, endTime)
		return &result
	}
	if nodeType != "condition" && nodeType != "condition_contact_field" && nodeType != "condition_tag" {
		return nil
	}

	config := getNodeConfig(node)
	field := getStringValue(config["field"])
	operator := getStringValue(config["operator"])
	expected := getStringValue(config["value"])
	switch nodeType {
	case "condition_tag":
		field = "contact_tag"
		if expected == "" {
			expected = getStringValue(config["tag_name"])
		}
		if operator == "" {
			operator = "equals"
		}
	case "condition_contact_field":
		field = safeContactField(getStringValue(config["contact_field"]))
	}
	if operator == "" {
		operator = "contains"
	}

	if field == "contact_tag" || field == "day_of_week" {
		result := false
		if field == "day_of_week" {
			result = weekdayMatches(businessNow().Weekday(), expected, operator)
		} else {
			result = compareAny(e.contactTags(companyID, contactID), expected, operator)
		}
		log.Printf("[BOT][COND] node %s field=%q operator=%q expected=%q -> %v", node.ID, field, operator, expected, result)
		return &result
	}

	actual := ""
	switch field {
	case "", "message":
		actual = incomingMessage
	case "contact_name":
		e.db.QueryRow("SELECT COALESCE(name, '') FROM contacts WHERE id = $1 AND company_id = $2", contactID, companyID).Scan(&actual)
	case "channel":
		e.db.QueryRow(`
			SELECT COALESCE(ch.name, '')
			FROM conversations c
			LEFT JOIN channels ch ON ch.id = c.channel_id
			WHERE c.id = $1 AND c.company_id = $2
		`, conversationID, companyID).Scan(&actual)
	case "team":
		e.db.QueryRow(`
			SELECT COALESCE(t.name, '')
			FROM conversations c
			LEFT JOIN teams t ON t.id = c.team_id
			WHERE c.id = $1 AND c.company_id = $2
		`, conversationID, companyID).Scan(&actual)
	case "agent":
		e.db.QueryRow(`
			SELECT COALESCE(u.email, '')
			FROM conversations c
			LEFT JOIN users u ON u.id = c.assigned_to
			WHERE c.id = $1 AND c.company_id = $2
		`, conversationID, companyID).Scan(&actual)
	case "funnel_stage":
		e.db.QueryRow(`
			SELECT s.name FROM deals d JOIN funnel_stages s ON s.id = d.stage_id
			WHERE d.contact_id = $1 AND d.company_id = $2
			ORDER BY (COALESCE(d.status, 'open') = 'open') DESC, d.updated_at DESC
			LIMIT 1
		`, contactID, companyID).Scan(&actual)
	case "hour":
		actual, expected, operator = hourCondition(businessNow().Hour(), expected, operator)
	case "custom_variable":
		actual = e.savedAnswers(conversationID)[variableName(getStringValue(config["variable_name"]))]
	default:
		e.db.QueryRow(fmt.Sprintf("SELECT COALESCE(%s, '') FROM contacts WHERE id = $1 AND company_id = $2", safeContactField(field)), contactID, companyID).Scan(&actual)
	}

	result := compareCondition(actual, expected, operator)
	log.Printf("[BOT][COND] node %s field=%q operator=%q expected=%q actual=%q -> %v", node.ID, field, operator, expected, actual, result)
	return &result
}

func (e *BotEngine) contactTags(companyID, contactID string) []string {
	var tags []string
	if err := e.db.QueryRow(`
		SELECT COALESCE(array_agg(t.name::text), '{}')
		FROM contact_tags ct
		JOIN tags t ON t.id = ct.tag_id
		WHERE ct.contact_id = $1 AND t.company_id = $2
	`, contactID, companyID).Scan(pq.Array(&tags)); err != nil {
		log.Printf("[BOT] Failed to read tags of contact %s: %v", contactID, err)
	}
	return tags
}

func safeContactField(field string) string {
	switch field {
	case "name", "email", "company_name", "city", "state", "origin", "notes", "phone":
		return field
	default:
		return "name"
	}
}

func compareCondition(actual, expected, operator string) bool {
	actual, expected = foldText(actual), foldText(expected)
	operator = strings.TrimSpace(strings.ToLower(operator))

	if expected == "" {
		// Every text "contains" nothing: a block without a value was always true.
		switch operator {
		case "equals", "equal", "igual", "igual_a", "is", "==",
			"not_equals", "not_equal", "diferente", "diferente_de", "!=",
			"is_empty", "vazio", "is_not_empty", "nao_vazio", "não_vazio":
		default:
			return oppositeOperator[operator] != ""
		}
	}

	switch operator {
	case "equals", "equal", "igual", "igual_a", "is", "==":
		return actual == expected
	case "not_equals", "not_equal", "diferente", "diferente_de", "!=":
		return actual != expected
	case "contains", "contem", "contém":
		return strings.Contains(actual, expected)
	case "not_contains", "nao_contem", "não_contém", "nao_contém":
		return !strings.Contains(actual, expected)
	case "starts_with", "comeca_com", "começa_com":
		return strings.HasPrefix(actual, expected)
	case "ends_with", "termina_com":
		return strings.HasSuffix(actual, expected)
	case "greater_than", "maior_que":
		return compareNumericOrText(actual, expected, func(a, b float64) bool { return a > b }, func(a, b string) bool { return a > b })
	case "less_than", "menor_que":
		return compareNumericOrText(actual, expected, func(a, b float64) bool { return a < b }, func(a, b string) bool { return a < b })
	case "is_empty", "vazio":
		return actual == ""
	case "is_not_empty", "nao_vazio", "não_vazio":
		return actual != ""
	default:
		return strings.Contains(actual, expected)
	}
}

// hourCondition compares hours as numbers: "8", "08" and "08:00" are the same,
// and 18 does not "contain" 8.
func hourCondition(hour int, expected, operator string) (string, string, string) {
	digits, _, _ := strings.Cut(strings.TrimSpace(expected), ":")
	if number, err := strconv.Atoi(strings.TrimRight(strings.ToLower(digits), "h ")); err == nil {
		expected = strconv.Itoa(number)
		switch operator {
		case "contains":
			operator = "equals"
		case "not_contains":
			operator = "not_equals"
		}
	}
	return strconv.Itoa(hour), expected, operator
}

func compareNumericOrText(actual, expected string, numeric func(float64, float64) bool, text func(string, string) bool) bool {
	actualNum, actualErr := strconv.ParseFloat(actual, 64)
	expectedNum, expectedErr := strconv.ParseFloat(expected, 64)
	if actualErr == nil && expectedErr == nil {
		return numeric(actualNum, expectedNum)
	}
	return text(actual, expected)
}

// executeNode processes a single node
func (e *BotEngine) executeNode(node BotNode, companyID, conversationID, contactID, instanceName, phone string) error {
	// Get the actual node type from data.nodeType (React Flow format)
	nodeType := getNodeType(node)

	// Get config from data.config
	config := getNodeConfig(node)

	switch nodeType {
	case "trigger_new_conversation", "trigger_inbox_message", "trigger_keyword", "trigger_off_hours", "trigger_tag_added", "trigger_funnel_stage", "trigger_no_response", "trigger_client_inactivity", "trigger_contact_created", "trigger_campaign_replied", "trigger_conversation_closed":
		return nil
	case "send_message", "send_text":
		msg, _ := config["message"].(string)
		if msg == "" {
			msg, _ = node.Data["message"].(string)
		}
		if msg != "" {
			node.Data["message"] = msg
		}
		return e.nodeSendMessage(node, companyID, conversationID, instanceName, phone)
	case "send_image":
		return e.nodeSendMedia(config, companyID, conversationID, instanceName, phone, "image")
	case "send_document":
		return e.nodeSendMedia(config, companyID, conversationID, instanceName, phone, "document")
	case "send_video":
		return e.nodeSendMedia(config, companyID, conversationID, instanceName, phone, "video")
	case "send_audio":
		return e.nodeSendAudio(config, companyID, conversationID, instanceName, phone)
	case "send_buttons", "send_list":
		msg, _ := config["message"].(string)
		if msg == "" {
			msg = "Escolha uma opcao:"
		}
		if nodeType == "send_buttons" {
			msg = appendOptionsToMessage(msg, getStringList(config["buttons"]))
		} else {
			msg = appendOptionsToMessage(msg, getStringList(config["options"]))
		}
		node.Data["message"] = msg
		return e.nodeSendMessage(node, companyID, conversationID, instanceName, phone)
	case "ask_question", "ask_text", "ask_options", "ask_email", "ask_phone":
		q, _ := config["question"].(string)
		if q == "" {
			q, _ = node.Data["question"].(string)
		}
		if q == "" && nodeType == "ask_email" {
			q = "Qual e o seu e-mail?"
		}
		if q == "" && nodeType == "ask_phone" {
			q = "Qual e o seu telefone?"
		}
		if q != "" {
			node.Data["question"] = q
		}
		if len(getStringList(config["options"])) > 0 {
			node.Data["options"] = toInterfaceList(getStringList(config["options"]))
		}
		return e.nodeAskQuestion(node, companyID, conversationID, instanceName, phone)
	case "condition", "condition_business_hours", "condition_contact_field", "condition_tag":
		return nil
	case "wait_response":
		return nil // The flow parks right after this node until the contact answers.
	case "delay", "wait_seconds", "wait_minutes", "wait_hours", "wait_business_hours":
		// Long delays never get here; runFlow schedules them instead.
		delay, _ := nodeDelayDuration(node)
		time.Sleep(delay)
		return nil
	case "add_tag", "action_add_tag":
		tn, _ := config["tag_name"].(string)
		if tn != "" {
			node.Data["tag_name"] = tn
		}
		return e.nodeAddTag(node, companyID, contactID)
	case "action_remove_tag":
		tn, _ := config["tag_name"].(string)
		if tn != "" {
			node.Data["tag_name"] = tn
		}
		return e.nodeRemoveTag(node, companyID, contactID)
	case "transfer_team", "action_transfer_team":
		tmID, _ := config["team_id"].(string)
		if tmID != "" {
			node.Data["team_id"] = tmID
		}
		tm, _ := config["team_name"].(string)
		if tm != "" {
			node.Data["team_name"] = tm
		}
		return e.nodeTransferTeam(node, companyID, conversationID)
	case "action_assign_agent":
		agentID, _ := config["agent_id"].(string)
		if agentID != "" {
			node.Data["agent_id"] = agentID
		}
		email, _ := config["agent_email"].(string)
		node.Data["agent_email"] = email
		return e.nodeAssignAgent(node, companyID, conversationID)
	case "action_update_contact":
		field, _ := config["contact_field"].(string)
		value, _ := config["contact_value"].(string)
		node.Data["contact_field"] = field
		node.Data["contact_value"] = value
		return e.nodeUpdateContact(node, companyID, conversationID, contactID, phone)
	case "action_change_funnel":
		return e.nodeChangeFunnel(config, companyID, conversationID, contactID)
	case "action_create_deal":
		return e.nodeCreateDeal(config, companyID, conversationID, contactID, phone)
	case "action_send_notification":
		return e.nodeSendNotification(config, companyID, conversationID, phone)
	case "call_webhook", "action_webhook":
		return e.nodeCallWebhook(node, companyID, conversationID, contactID)
	case "glpi_open_ticket":
		return e.nodeGLPIOpenTicket(companyID, conversationID, contactID, instanceName, phone)
	case "glpi_check_status":
		return e.nodeGLPICheckStatus(companyID, conversationID, contactID, instanceName, phone)
	case "glpi_check_cnpj":
		return e.nodeGLPICheckCNPJ(companyID, conversationID, contactID, instanceName, phone)
	case "end", "action_close_conversation":
		cc, _ := config["close_conversation"].(bool)
		if nodeType == "action_close_conversation" {
			cc = true
		}
		node.Data["close_conversation"] = cc
		return e.nodeEnd(node, companyID, conversationID)
	default:
		log.Printf("[BOT] Unknown node type: %s", nodeType)
		return nil
	}
}

func (e *BotEngine) nodeSendMessage(node BotNode, companyID, conversationID, instanceName, phone string) error {
	message, _ := node.Data["message"].(string)
	if message == "" {
		if cfg, ok := node.Data["config"].(map[string]interface{}); ok {
			message, _ = cfg["message"].(string)
		}
	}
	if message == "" {
		return nil
	}

	return e.sendBotText(companyID, conversationID, instanceName, phone, message, "text")
}

func (e *BotEngine) nodeSendMedia(config map[string]interface{}, companyID, conversationID, instanceName, phone, mediaType string) error {
	mediaURL := firstString(config, "media_url", "url", "file_url", "image_url", "document_url", "video_url")
	caption := firstString(config, "caption", "message")
	fileName := firstString(config, "file_name", "filename", "name")
	if mediaURL == "" {
		if caption != "" {
			return e.sendBotText(companyID, conversationID, instanceName, phone, caption, "text")
		}
		return nil
	}

	// For webchat, save directly (no Evolution API)
	if instanceName == "" || phone == "" {
		if e.conversationChannelType(companyID, conversationID) == "webchat" {
			return e.saveBotMessage(companyID, conversationID, e.replaceVariables(caption, companyID, conversationID, phone), mediaType, mediaURL, fileName, "")
		}
		return fmt.Errorf("cannot send bot media: instanceName='%s' phone='%s'", instanceName, phone)
	}

	externalID, err := e.evo.SendMediaMessage(instanceName, phone, mediaType, e.mediaLink(mediaURL), e.replaceVariables(caption, companyID, conversationID, phone), fileName)
	if err != nil {
		return err
	}
	return e.saveBotMessage(companyID, conversationID, e.replaceVariables(caption, companyID, conversationID, phone), mediaType, mediaURL, fileName, externalID)
}

func (e *BotEngine) nodeSendAudio(config map[string]interface{}, companyID, conversationID, instanceName, phone string) error {
	audioURL := firstString(config, "audio_url", "media_url", "url", "file_url")
	if audioURL == "" {
		return nil
	}

	if instanceName == "" || phone == "" {
		if e.conversationChannelType(companyID, conversationID) == "webchat" {
			return e.saveBotMessage(companyID, conversationID, "", "audio", audioURL, "", "")
		}
		return fmt.Errorf("cannot send bot audio: instanceName='%s' phone='%s'", instanceName, phone)
	}

	externalID, err := e.evo.SendAudioMessage(instanceName, phone, e.mediaLink(audioURL))
	if err != nil {
		return err
	}
	return e.saveBotMessage(companyID, conversationID, "", "audio", audioURL, "", externalID)
}

func (e *BotEngine) sendBotText(companyID, conversationID, instanceName, phone, message, messageType string) error {
	message = e.replaceVariables(message, companyID, conversationID, phone)
	botName := e.botNameForConversation(companyID, conversationID)
	outboundMessage := formatBotOutboundMessage(botName, message)

	// For webchat conversations (no phone/instance), just save the message.
	// The visitor receives it via WebSocket broadcast from saveBotMessage.
	if instanceName == "" || phone == "" {
		if e.conversationChannelType(companyID, conversationID) == "webchat" {
			log.Printf("[BOT] Sending webchat message for conversation %s", conversationID)
			return e.saveBotMessage(companyID, conversationID, message, messageType, "", "", "")
		}
		return fmt.Errorf("cannot send bot text: instanceName='%s' phone='%s'", instanceName, phone)
	}

	var externalID string
	var err error
	externalID, err = e.evo.SendTextMessage(instanceName, phone, outboundMessage)
	if err != nil {
		return err
	}
	return e.saveBotMessage(companyID, conversationID, message, messageType, "", "", externalID)
}

func (e *BotEngine) conversationChannelType(companyID, conversationID string) string {
	var channelType string
	e.db.QueryRow(`
		SELECT COALESCE(ch.type, '')
		FROM conversations c LEFT JOIN channels ch ON ch.id = c.channel_id
		WHERE c.id = $1 AND c.company_id = $2
	`, conversationID, companyID).Scan(&channelType)
	return channelType
}

func (e *BotEngine) saveBotMessage(companyID, conversationID, content, messageType, mediaURL, fileName, externalID string) error {
	msgID := uuid.New().String()
	botName := e.botNameForConversation(companyID, conversationID)
	_, err := e.db.Exec(`
		INSERT INTO messages (id, conversation_id, company_id, sender_type, content, message_type, media_url, external_id, status, metadata, media_filename)
		VALUES ($1, $2, $3, 'bot', NULLIF($4, ''), $5, NULLIF($6, ''), $7, 'sent', jsonb_build_object('bot_name', $8::text), NULLIF($9, ''))
	`, msgID, conversationID, companyID, content, messageType, mediaURL, externalID, botName, truncateRunes(fileName, 255))
	if err != nil {
		return err
	}

	preview := messagePreview(content, messageType)
	e.db.Exec("UPDATE conversations SET last_message_at = NOW(), last_message_preview = $1, updated_at = NOW() WHERE id = $2", preview, conversationID)
	// Uploads only open with a signature, and the team's screen takes every
	// file from this server. The site chat opens an outside link by itself.
	teamURL := mediaURL
	if mediaURL != "" && e.evo != nil {
		teamURL = SignedMediaPath(msgID, companyID, e.evo.cfg.JWTSecret, time.Now().Add(9*time.Minute))
		if strings.HasPrefix(mediaURL, "/uploads/") {
			mediaURL = teamURL
		}
	}

	e.wsHub.BroadcastToCompany(companyID, "new_message", map[string]interface{}{
		"id": msgID, "conversation_id": conversationID,
		"sender_type": "bot", "content": content, "preview": preview, "message_type": messageType,
		"media_url": teamURL, "media_filename": fileName, "sender_name": botName, "metadata": map[string]interface{}{"bot_name": botName},
		"status": "sent", "created_at": time.Now(),
	})

	// Also push to widget visitor WebSocket room so the embed chat updates instantly.
	e.wsHub.BroadcastToRoom("widget:"+conversationID, "new_message", map[string]interface{}{
		"id": msgID, "conversation_id": conversationID,
		"sender_type": "bot", "content": content, "message_type": messageType,
		"media_url": mediaURL, "sender_name": botName, "created_at": time.Now(),
	})
	return nil
}

func (e *BotEngine) botNameForConversation(companyID, conversationID string) string {
	var botName string
	err := e.db.QueryRow(`
		SELECT COALESCE(NULLIF(bf.bot_name, ''), bf.name, 'Assistente')
		FROM bot_executions be
		JOIN bot_flows bf ON bf.id = be.flow_id
		WHERE be.conversation_id = $1 AND bf.company_id = $2
		ORDER BY be.started_at DESC
		LIMIT 1
	`, conversationID, companyID).Scan(&botName)
	if err != nil || strings.TrimSpace(botName) == "" {
		return "Assistente"
	}
	return strings.TrimSpace(botName)
}

func formatBotOutboundMessage(botName, message string) string {
	botName = strings.TrimSpace(botName)
	message = strings.TrimSpace(message)
	if botName == "" || message == "" {
		return message
	}
	prefix := "*" + botName + ":*"
	if strings.HasPrefix(message, prefix) {
		return message
	}
	return prefix + "\n" + message
}

func firstString(config map[string]interface{}, keys ...string) string {
	for _, key := range keys {
		if value, ok := config[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func (e *BotEngine) nodeAskQuestion(node BotNode, companyID, conversationID, instanceName, phone string) error {
	question, _ := node.Data["question"].(string)
	if question == "" {
		return nil
	}

	// Build message with options
	message := question
	if options, ok := node.Data["options"].([]interface{}); ok && len(options) > 0 {
		message += "\n"
		for i, opt := range options {
			if optStr, ok := opt.(string); ok && optStr != "" {
				message += fmt.Sprintf("\n%d. %s", i+1, optStr)
			}
		}
	}
	message = e.replaceVariables(message, companyID, conversationID, phone)

	// For webchat conversations, just save the message (delivered via WebSocket)
	if instanceName == "" || phone == "" {
		if e.conversationChannelType(companyID, conversationID) == "webchat" {
			log.Printf("[BOT] Sending webchat question for conversation %s", conversationID)
			return e.saveBotMessage(companyID, conversationID, message, "text", "", "", "")
		}
		return fmt.Errorf("cannot send bot question: instanceName='%s' phone='%s'", instanceName, phone)
	}

	// Send via WhatsApp
	botName := e.botNameForConversation(companyID, conversationID)
	outboundMessage := formatBotOutboundMessage(botName, message)
	externalID, err := e.evo.SendTextMessage(instanceName, phone, outboundMessage)
	if err != nil {
		log.Printf("[BOT] Failed to send question to %s via %s: %v", phone, instanceName, err)
		return err
	}

	// Save message
	return e.saveBotMessage(companyID, conversationID, message, "text", "", "", externalID)
}

func (e *BotEngine) nodeAddTag(node BotNode, companyID, contactID string) error {
	tagName, _ := node.Data["tag_name"].(string)
	if tagName == "" {
		return nil
	}

	// Find or create tag
	var tagID string
	err := e.db.QueryRow("SELECT id FROM tags WHERE company_id = $1 AND LOWER(name) = LOWER($2) ORDER BY name = $2 DESC LIMIT 1", companyID, tagName).Scan(&tagID)
	if err != nil {
		tagID = uuid.New().String()
		e.db.Exec("INSERT INTO tags (id, company_id, name) VALUES ($1, $2, $3)", tagID, companyID, tagName)
	}

	// Add to contact
	e.db.Exec("INSERT INTO contact_tags (contact_id, tag_id) VALUES ($1, $2) ON CONFLICT DO NOTHING", contactID, tagID)

	return nil
}

func (e *BotEngine) nodeRemoveTag(node BotNode, companyID, contactID string) error {
	tagName, _ := node.Data["tag_name"].(string)
	if tagName == "" {
		return nil
	}

	_, err := e.db.Exec(`
		DELETE FROM contact_tags
		WHERE contact_id = $1
		  AND tag_id IN (SELECT id FROM tags WHERE company_id = $2 AND name ILIKE $3)
	`, contactID, companyID, tagName)
	return err
}

func (e *BotEngine) nodeTransferTeam(node BotNode, companyID, conversationID string) error {
	teamID, _ := node.Data["team_id"].(string)
	teamName, _ := node.Data["team_name"].(string)
	if teamID == "" && teamName == "" {
		return nil
	}

	if teamID == "" {
		err := e.db.QueryRow("SELECT id FROM teams WHERE company_id = $1 AND name ILIKE $2 AND is_active = true", companyID, teamName).Scan(&teamID)
		if err != nil {
			return nil
		}
	} else {
		var exists bool
		if err := e.db.QueryRow("SELECT EXISTS(SELECT 1 FROM teams WHERE id = $1 AND company_id = $2 AND is_active = true)", teamID, companyID).Scan(&exists); err != nil {
			return fmt.Errorf("falha ao verificar time %s: %w", teamID, err)
		}
		if !exists {
			// Returning nil let the flow carry on to whatever came next —
			// often an end node that closed the conversation. The customer
			// asked for a human and was hung up on instead. Failing here
			// stops the flow and leaves the conversation open.
			return fmt.Errorf("time %s não encontrado ou inativo", teamID)
		}
	}

	if _, err := e.db.Exec("UPDATE conversations SET team_id = $1, updated_at = NOW() WHERE id = $2 AND company_id = $3", teamID, conversationID, companyID); err != nil {
		return err
	}

	// Pause bot when transferring to human attendance.
	if err := pauseConversationAutomationState(e.db, conversationID); err != nil {
		return fmt.Errorf("falha ao pausar automação após transferir: %w", err)
	}

	// The bot writes the team straight to the table, so without this nobody
	// open in the chat saw the transfer until they reloaded.
	publishConversationState(e.db, e.wsHub, companyID, conversationID)
	distributeConversation(e.db, e.wsHub, companyID, conversationID)

	return nil
}

func (e *BotEngine) nodeAssignAgent(node BotNode, companyID, conversationID string) error {
	userID, _ := node.Data["agent_id"].(string)
	agentEmail, _ := node.Data["agent_email"].(string)
	if strings.TrimSpace(userID) == "" && strings.TrimSpace(agentEmail) == "" {
		return nil
	}

	if userID == "" {
		err := e.db.QueryRow(`
			SELECT id
			FROM users
			WHERE company_id = $1 AND LOWER(email) = LOWER($2) AND is_active = true
			LIMIT 1
		`, companyID, agentEmail).Scan(&userID)
		if err != nil {
			// Same reasoning as nodeTransferToTeam: continuing the flow here
			// silently dropped the customer instead of reaching a human.
			return fmt.Errorf("atendente %s não encontrado ou inativo", agentEmail)
		}
	} else {
		var exists bool
		if err := e.db.QueryRow("SELECT EXISTS(SELECT 1 FROM users WHERE id = $1 AND company_id = $2 AND is_active = true)", userID, companyID).Scan(&exists); err != nil {
			return fmt.Errorf("falha ao verificar atendente %s: %w", userID, err)
		}
		if !exists {
			return fmt.Errorf("atendente %s não encontrado ou inativo", userID)
		}
	}

	_, err := e.db.Exec(`
		UPDATE conversations
		SET assigned_to = $1, status = 'in_progress', updated_at = NOW()
		WHERE id = $2 AND company_id = $3
	`, userID, conversationID, companyID)
	if err != nil {
		return err
	}
	if err := pauseConversationAutomationState(e.db, conversationID); err != nil {
		return err
	}
	publishConversationState(e.db, e.wsHub, companyID, conversationID)
	return nil
}

var typedPhonePattern = regexp.MustCompile(`\+?\(?\d[\d\s().-]{8,}\d`)

// contactFieldValue takes the phone or the e-mail out of a sentence such as
// "meu número é (11) 98765-4321" and keeps the rest within the column's size.
// Empty means the answer does not hold one.
func contactFieldValue(field, value string) string {
	value = strings.TrimSpace(value)
	limit := 255
	switch field {
	case "phone":
		phone := NormalizeEvolutionPhone(typedPhonePattern.FindString(value))
		if !ValidPhone(phone) {
			return ""
		}
		return phone
	case "email":
		email, _ := emailAnswer(value)
		return email
	case "notes":
		return value
	case "state", "origin":
		limit = 100
	}
	if runes := []rune(value); len(runes) > limit {
		return string(runes[:limit])
	}
	return value
}

func (e *BotEngine) nodeUpdateContact(node BotNode, companyID, conversationID, contactID, phone string) error {
	field, _ := node.Data["contact_field"].(string)
	value, _ := node.Data["contact_value"].(string)
	field = safeContactField(field)
	value = e.replaceVariables(value, companyID, conversationID, phone)
	typed := value
	if value = contactFieldValue(field, value); value == "" {
		if strings.TrimSpace(typed) == "" {
			return nil
		}
		return e.addBotExecutionNote(companyID, conversationID, fmt.Sprintf("O robô não atualizou o cadastro: %q não parece ser um dado válido para o campo.", truncatePreview(typed, 100)))
	}
	if field == "phone" {
		if other, found := FindContactIDByPhone(e.db, companyID, value); found && other != contactID {
			return e.addBotExecutionNote(companyID, conversationID, "O robô não atualizou o telefone: "+value+" já é de outro contato.")
		}
	}

	_, err := e.db.Exec(fmt.Sprintf(`
		UPDATE contacts
		SET %s = $1, updated_at = NOW()
		WHERE id = $2 AND company_id = $3
	`, field), value, contactID, companyID)
	return err
}

func (e *BotEngine) addBotExecutionNote(companyID, conversationID, content string) error {
	msgID := uuid.New().String()
	_, err := e.db.Exec(`
		INSERT INTO messages (id, conversation_id, company_id, sender_type, content, message_type, is_private, status)
		VALUES ($1, $2, $3, 'bot', $4, 'text', true, 'sent')
	`, msgID, conversationID, companyID, content)
	if err != nil {
		return err
	}

	e.wsHub.BroadcastToCompany(companyID, "new_message", map[string]interface{}{
		"id":              msgID,
		"conversation_id": conversationID,
		"sender_type":     "bot",
		"content":         content,
		"message_type":    "text",
		"is_private":      true,
		"sender_name":     "Bot",
		"status":          "sent",
		"created_at":      time.Now(),
	})
	return err
}

func (e *BotEngine) nodeCallWebhook(node BotNode, companyID, conversationID, contactID string) error {
	config := getNodeConfig(node)
	url := firstString(config, "url", "webhook_url")
	if url == "" {
		return nil
	}

	if err := ValidatePublicURL(url); err != nil {
		return err
	}

	method := strings.ToUpper(firstString(config, "method"))
	if method == "" {
		method = http.MethodPost
	}

	payload := map[string]interface{}{
		"conversation_id": conversationID,
		"contact_id":      contactID,
		"company_id":      companyID,
		"node_id":         node.ID,
		"node_type":       getNodeType(node),
		"config":          config,
		"variables":       e.savedAnswers(conversationID),
		"contact": map[string]string{
			"name":    e.replaceVariables("{{nome}}", companyID, conversationID, ""),
			"phone":   e.replaceVariables("{{telefone}}", companyID, conversationID, ""),
			"email":   e.replaceVariables("{{email}}", companyID, conversationID, ""),
			"company": e.replaceVariables("{{empresa}}", companyID, conversationID, ""),
		},
	}

	var body io.Reader
	if method != http.MethodGet {
		raw, _ := json.Marshal(payload)
		body = bytes.NewBuffer(raw)
	}

	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return err
	}
	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")
	}

	client := NewGuardedHTTPClient(15 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		data, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("webhook returned %d: %s", resp.StatusCode, string(data))
	}
	return nil
}

func (e *BotEngine) nodeGLPIOpenTicket(companyID, conversationID, contactID, instanceName, phone string) error {
	if e.glpiFlow != nil {
		e.glpiFlow.StartGLPIFlow(companyID, conversationID, contactID, instanceName, phone, "open_ticket")
	}
	return nil
}

func (e *BotEngine) nodeGLPICheckStatus(companyID, conversationID, contactID, instanceName, phone string) error {
	if e.glpiFlow != nil {
		e.glpiFlow.StartGLPIFlow(companyID, conversationID, contactID, instanceName, phone, "check_status")
	}
	return nil
}

func (e *BotEngine) nodeGLPICheckCNPJ(companyID, conversationID, contactID, instanceName, phone string) error {
	if e.glpiFlow != nil {
		e.glpiFlow.StartGLPIFlow(companyID, conversationID, contactID, instanceName, phone, "check_cnpj")
	}
	return nil
}

func (e *BotEngine) nodeEnd(node BotNode, companyID, conversationID string) error {
	closeConv, _ := node.Data["close_conversation"].(bool)
	if closeConv {
		_, err := e.db.Exec("UPDATE conversations SET resolved_at = CASE WHEN status = 'resolved' THEN COALESCE(resolved_at, NOW()) ELSE NOW() END, status = 'resolved', assigned_to = NULL, updated_at = NOW() WHERE id = $1 AND company_id = $2", conversationID, companyID)
		if err != nil {
			return err
		}
		if err := clearConversationAutomationState(e.db, conversationID); err != nil {
			return err
		}
		publishConversationState(e.db, e.wsHub, companyID, conversationID)
		return nil
	}
	return nil
}

// PauseBotForConversation stops any running bot when a human takes over
func (e *BotEngine) PauseBotForConversation(conversationID string) {
	_ = pauseConversationAutomationState(e.db, conversationID)
}
