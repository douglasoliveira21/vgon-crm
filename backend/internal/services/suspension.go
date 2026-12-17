package services

import "database/sql"

// CompanySuspended tells whether the company was turned off. Its messages are
// still stored, but nothing is sent on its behalf.
func CompanySuspended(db *sql.DB, companyID string) bool {
	var active bool
	err := db.QueryRow("SELECT COALESCE(is_active, true) FROM companies WHERE id = $1", companyID).Scan(&active)
	return err == nil && !active
}
