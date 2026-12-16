package services

import (
	"database/sql"
	"log"

	"github.com/evocrm/backend/internal/websocket"
)

// Team distribution rules. Anything else (including rules offered by older
// versions that never had settings behind them) behaves like manual: the
// conversation waits in the team's queue until somebody takes it.
const (
	distributionRoundRobin     = "round-robin"
	distributionLeastBusy      = "least-busy"
	distributionFirstAvailable = "first-available"
)

// distributeConversation applies the rule of the conversation's team. It only
// considers members who are connected and not marked as busy; with nobody
// available the conversation stays in the queue, visible to the whole team.
// A conversation that already has an attendant is never touched.
func distributeConversation(db *sql.DB, hub *websocket.Hub, companyID, conversationID string) {
	assigned, err := assignByTeamRule(db, companyID, conversationID)
	if err != nil {
		// The transfer itself already worked; the queue is a safe fallback.
		log.Printf("[DISTRIBUTION] conversation %s left in the team queue: %v", conversationID, err)
		return
	}
	if assigned {
		publishConversationState(db, hub, companyID, conversationID)
	}
}

func assignByTeamRule(db *sql.DB, companyID, conversationID string) (bool, error) {
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	// Locking the team makes simultaneous transfers take turns, otherwise
	// they would all pick the same "next" member.
	var teamID, rule string
	err = tx.QueryRow(`
		SELECT t.id, COALESCE(t.distribution_rule, 'manual')
		FROM conversations c
		JOIN teams t ON t.id = c.team_id AND t.company_id = c.company_id
		WHERE c.id = $1 AND c.company_id = $2 AND c.assigned_to IS NULL
		  AND c.status <> 'resolved' AND COALESCE(t.is_active, true)
		FOR UPDATE OF t
	`, conversationID, companyID).Scan(&teamID, &rule)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	var order string
	switch rule {
	case distributionRoundRobin:
		order = "tu.last_assigned_at ASC NULLS FIRST, tu.created_at, u.id"
	case distributionLeastBusy:
		order = `(SELECT COUNT(*) FROM conversations busy
			WHERE busy.assigned_to = u.id AND busy.company_id = $2
			  AND busy.status IN ('open', 'in_progress', 'pending')),
			tu.last_assigned_at ASC NULLS FIRST, u.id`
	case distributionFirstAvailable:
		order = "tu.created_at, u.id"
	default:
		return false, nil
	}

	var userID string
	err = tx.QueryRow(`
		SELECT u.id
		FROM team_users tu
		JOIN users u ON u.id = tu.user_id
		WHERE tu.team_id = $1 AND u.company_id = $2
		  AND COALESCE(u.is_active, true) AND COALESCE(u.is_online, false)
		  AND COALESCE(u.availability_status, 'online') = 'online'
		  -- Supervisors only receive when the team has no attendants at all.
		  AND (NOT COALESCE(tu.is_supervisor, false) OR NOT EXISTS (
			SELECT 1 FROM team_users member
			WHERE member.team_id = tu.team_id AND NOT COALESCE(member.is_supervisor, false)
		  ))
		ORDER BY `+order+`
		LIMIT 1
	`, teamID, companyID).Scan(&userID)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	result, err := tx.Exec(`
		UPDATE conversations SET assigned_to = $1, status = 'in_progress', updated_at = NOW()
		WHERE id = $2 AND company_id = $3 AND team_id = $4 AND assigned_to IS NULL AND status <> 'resolved'
	`, userID, conversationID, companyID, teamID)
	if err != nil {
		return false, err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return false, nil
	}
	if _, err := tx.Exec(`UPDATE team_users SET last_assigned_at = clock_timestamp() WHERE team_id = $1 AND user_id = $2`, teamID, userID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
