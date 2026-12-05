package legacymigrate

const captureWorkAllowed = `NOT (archive_auxiliary_kind<>'' AND (archive_state<>'available' OR
	(delivery_purpose='archive_only' AND archive_manual_requested_at='')))`
