package session

const v2StatsMessages = `
	WITH messages AS (
		SELECT entry.sequence, entry.session_id, entry.type, entry.legacy_message_id,
			COALESCE(json_extract(entry.native, '$.time.created'), legacy.time_created) AS created,
			COALESCE(entry.native, legacy.data) AS data, session.parent_id IS NOT NULL AS subagent,
			COALESCE(fields.time_created, session.time_created) AS session_created, fork.session_id AS fork_id
		FROM session_transcript AS entry
		JOIN session ON session.id = entry.session_id
		LEFT JOIN message AS legacy ON legacy.id = entry.legacy_message_id
		LEFT JOIN session_v2_fields AS fields ON fields.session_id = session.id
		LEFT JOIN session_v2_fork AS fork ON fork.session_id = session.id
		WHERE entry.type IN ('user', 'assistant') AND (?1 IS NULL OR session.project_id = ?1)
	), scoped AS (
		SELECT * FROM messages
		WHERE created < ?2 AND (?3 IS NULL OR created >= ?3)
			AND (fork_id IS NULL OR created >= session_created)
	)
`

const v2StatsMessageQuery = v2StatsMessages + `
	SELECT session_id, subagent, type, created,
		COALESCE(json_extract(data, '$.model.providerID'), json_extract(data, '$.providerID'), ''),
		COALESCE(json_extract(data, '$.model.id'), json_extract(data, '$.modelID'), ''),
		COALESCE(json_extract(data, '$.model.variant'), json_extract(data, '$.variant'), ''),
		COALESCE(json_extract(data, '$.tokens.input'), 0),
		COALESCE(json_extract(data, '$.tokens.output'), 0),
		COALESCE(json_extract(data, '$.tokens.reasoning'), 0),
		COALESCE(json_extract(data, '$.tokens.cache.read'), 0),
		COALESCE(json_extract(data, '$.tokens.cache.write'), 0),
		COALESCE(json_extract(data, '$.cost'), 0)
	FROM scoped ORDER BY created, sequence
`

const v2StatsToolQuery = v2StatsMessages + `
	SELECT name, status, duration FROM (
		SELECT
			COALESCE(json_extract(part.data, '$.tool'), '') AS name,
			COALESCE(json_extract(part.data, '$.state.status'), '') AS status,
			CASE WHEN ?4 THEN json_extract(part.data, '$.state.time.end')
				- COALESCE(json_extract(part.data, '$.state.time.start'), part.time_created) END AS duration,
			0 AS native, scoped.created, scoped.sequence, part.rowid AS ordinal
		FROM scoped JOIN part ON part.message_id = scoped.legacy_message_id
		WHERE scoped.type = 'assistant' AND part.type = 'tool'
		UNION ALL
		SELECT
			COALESCE(json_extract(content.value, '$.name'), ''),
			COALESCE(json_extract(content.value, '$.state.status'), ''),
			CASE WHEN ?4 THEN json_extract(content.value, '$.time.completed')
				- COALESCE(json_extract(content.value, '$.time.ran'), json_extract(content.value, '$.time.created')) END,
			1, scoped.created, scoped.sequence, content.key
		FROM scoped, json_each(scoped.data, '$.content') AS content
		WHERE scoped.type = 'assistant' AND scoped.legacy_message_id IS NULL
			AND json_extract(content.value, '$.type') = 'tool'
	) ORDER BY native, created, sequence, ordinal
`
