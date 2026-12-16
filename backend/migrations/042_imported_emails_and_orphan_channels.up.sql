-- Remembers every e-mail already read from a mailbox, even after its message
-- or contact is deleted; otherwise the next reading brought them back.
CREATE TABLE IF NOT EXISTS imported_emails (
    channel_id UUID NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    external_id VARCHAR(255) NOT NULL,
    imported_at TIMESTAMP NOT NULL DEFAULT NOW(),
    PRIMARY KEY (channel_id, external_id)
);

INSERT INTO imported_emails (channel_id, external_id)
SELECT DISTINCT conv.channel_id, m.external_id
FROM messages m
JOIN conversations conv ON conv.id = m.conversation_id
JOIN channels ch ON ch.id = conv.channel_id AND ch.type = 'email'
WHERE m.message_type = 'email' AND m.sender_type = 'contact' AND NULLIF(m.external_id, '') IS NOT NULL
ON CONFLICT DO NOTHING;

-- Removing a WhatsApp instance left its channel looking connected.
UPDATE channels ch
SET status = 'disconnected', is_active = false, updated_at = NOW()
WHERE ch.type = 'whatsapp'
  AND NOT EXISTS (SELECT 1 FROM whatsapp_instances wi WHERE wi.channel_id = ch.id);
