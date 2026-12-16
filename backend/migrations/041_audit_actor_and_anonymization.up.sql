-- Deleting a user clears audit_logs.user_id, but the author is part of the
-- entry's hash, so the integrity check failed from then on. actor_id keeps who
-- it was and deliberately has no foreign key.
ALTER TABLE audit_logs ADD COLUMN IF NOT EXISTS actor_id UUID;
UPDATE audit_logs SET actor_id = user_id WHERE actor_id IS NULL AND user_id IS NOT NULL;

-- Contacts anonymized before this version kept the company found in GLPI.
UPDATE contacts
SET customer_company_id = NULL, glpi_cnpj = NULL, glpi_entity_id = NULL,
    glpi_entity_name = NULL, glpi_validated_at = NULL
WHERE name = 'Contato anonimizado' AND phone IS NULL AND email IS NULL;
