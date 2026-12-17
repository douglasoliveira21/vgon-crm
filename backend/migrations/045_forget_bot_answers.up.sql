-- Answers given to the bot by people already anonymized or deleted.
UPDATE bot_executions SET context = context - 'variables' - 'last_response' - 'external_result'
WHERE context IS NOT NULL
  AND (contact_id IS NULL OR contact_id IN (SELECT id FROM contacts WHERE name = 'Contato anonimizado' AND phone IS NULL AND email IS NULL));
