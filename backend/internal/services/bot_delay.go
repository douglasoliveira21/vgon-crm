package services

import (
	"fmt"
	"log"
	"time"
)

// maxInlineDelay is the longest pause a flow may spend holding a job worker.
// Anything longer is handed back to the queue as a scheduled continuation.
const maxInlineDelay = 10 * time.Second

var businessLocation = func() *time.Location {
	location, err := time.LoadLocation("America/Sao_Paulo")
	if err != nil {
		return time.FixedZone("BRT", -3*60*60)
	}
	return location
}()

// businessNow is the wall clock used by flow schedules. The server itself
// runs in UTC and must stay that way: the database columns carry no offset.
func businessNow() time.Time { return time.Now().In(businessLocation) }

// nodeDelayDuration reports how long a timed wait node pauses the flow.
// wait_response is not one of them: it waits for the contact, not the clock.
func nodeDelayDuration(node BotNode) (time.Duration, bool) {
	config := getNodeConfig(node)
	seconds := 0.0
	switch getNodeType(node) {
	case "wait_business_hours":
		startTime, _ := config["start_time"].(string)
		endTime, _ := config["end_time"].(string)
		seconds = secondsUntilBusinessHours(startTime, endTime)
	case "delay", "wait_seconds", "wait_minutes", "wait_hours":
		if value, ok := getNumber(config["seconds"]); ok {
			seconds = value
		}
		if value, ok := getNumber(config["minutes"]); ok {
			seconds = value * 60
		}
		if value, ok := getNumber(config["hours"]); ok {
			seconds = value * 3600
		}
	default:
		return 0, false
	}
	if seconds <= 0 {
		// The builder shows these defaults without storing them.
		switch getNodeType(node) {
		case "wait_minutes":
			seconds = 5 * 60
		case "wait_hours":
			seconds = 3600
		default:
			seconds = 5
		}
	}
	return time.Duration(seconds * float64(time.Second)), true
}

// scheduleContinuation parks the execution and queues the next node for when
// the delay ends, freeing the worker meanwhile. The execution stays 'running',
// so a human takeover still pauses it and the queued job then does nothing.
func (e *BotEngine) scheduleContinuation(payload botFlowJobPayload, execID, nextID string, delay time.Duration) error {
	if _, err := e.db.Exec(`
		UPDATE bot_executions
		SET context = COALESCE(context, '{}'::jsonb) || jsonb_build_object(
			'current_node_id', $1::text,
			'resume_at', NOW() + ($2 * INTERVAL '1 second')
		)
		WHERE id = $3
	`, nextID, int(delay.Seconds()), execID); err != nil {
		return fmt.Errorf("falha ao agendar continuação: %w", err)
	}
	payload.ExecutionID = execID
	payload.StartNodeID = nextID
	log.Printf("[BOT] Flow %s paused for %s before node %s", payload.FlowID, delay, nextID)
	e.enqueueFlowAt(payload, time.Now().Add(delay))
	return nil
}
