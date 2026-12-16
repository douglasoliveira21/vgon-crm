-- Round robin needs to know who received a conversation last.
ALTER TABLE team_users ADD COLUMN IF NOT EXISTS last_assigned_at TIMESTAMP;

-- Distribution rules were stored but never applied, so every team has been
-- working as a shared queue. Keep it that way until somebody picks a rule on
-- purpose, instead of changing how all teams work on the day of the update.
UPDATE teams SET distribution_rule = 'manual', updated_at = NOW()
WHERE distribution_rule IS DISTINCT FROM 'manual';
ALTER TABLE teams ALTER COLUMN distribution_rule SET DEFAULT 'manual';

-- Deals dragged to a won/lost stage kept status 'open', which left the sales
-- metrics at zero.
UPDATE deals d SET status = 'won', won_at = COALESCE(d.won_at, d.updated_at, NOW())
FROM funnel_stages s
WHERE s.id = d.stage_id AND COALESCE(s.is_won, false) AND COALESCE(d.status, 'open') = 'open';
UPDATE deals d SET status = 'lost', lost_at = COALESCE(d.lost_at, d.updated_at, NOW())
FROM funnel_stages s
WHERE s.id = d.stage_id AND COALESCE(s.is_lost, false) AND COALESCE(d.status, 'open') = 'open';

-- '' counts as a phone number for the unique index.
UPDATE contacts SET phone = NULL WHERE TRIM(phone) = '';
