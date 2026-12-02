package hooks

import (
	"database/sql"
	"encoding/binary"
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/kit/agents"
)

// Agy's /btw transcript starts at the user's question. The host stores the
// side-question type and its fork reference in the sibling conversation DB.
func antigravityBTWParent(transcript, sessionID string) string {
	brain, id, ok := antigravityBrainRootAndConvID(transcript)
	if !ok || filepath.Base(brain) != "brain" || !isUUID(id) || normalizeAntigravitySessionID(id) != sessionID {
		return ""
	}
	path := filepath.Join(filepath.Dir(brain), "conversations", id+".db")
	parent, err := agents.ReadHostSessionDB(path, func(db *sql.DB) (string, error) {
		return agySideQuestionParent(db, id)
	})
	if err != nil {
		return ""
	}
	return normalizeAntigravitySessionID(parent)
}

func agySideQuestionParent(db *sql.DB, id string) (string, error) {
	// CORTEX_TRAJECTORY_TYPE_SIDE_QUESTION = 22. A normal fork also has a
	// parent reference, so it must satisfy the type check before being labeled.
	rows, err := db.Query(`SELECT data FROM parent_references WHERE length(data) <= 1024
		AND EXISTS (SELECT 1 FROM trajectory_meta WHERE cascade_id=? AND trajectory_type=22)`, id)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var parent string
	for rows.Next() {
		var ref []byte
		if err := rows.Scan(&ref); err != nil {
			return "", err
		}
		if candidate := agyForkConversationID(ref); candidate != "" {
			if strings.EqualFold(candidate, id) || (parent != "" && candidate != parent) {
				return "", nil
			}
			parent = candidate
		}
	}
	return parent, rows.Err()
}

// CortexTrajectoryReference uses only strings and varints. Field 1 is the
// trajectory ID; field 6 is the conversation that owns that trajectory.
func agyForkConversationID(data []byte) string {
	var referenceType uint64
	var conversationID string
	for len(data) > 0 {
		tag, n := binary.Uvarint(data)
		if n <= 0 || tag>>3 == 0 {
			return ""
		}
		data = data[n:]
		value, n := binary.Uvarint(data)
		if n <= 0 {
			return ""
		}
		data = data[n:]
		switch tag & 7 {
		case 0:
			if tag>>3 == 5 {
				referenceType = value
			}
		case 2:
			if value > uint64(len(data)) {
				return ""
			}
			if tag>>3 == 6 {
				conversationID = string(data[:value])
			}
			data = data[value:]
		default:
			return ""
		}
	}
	if referenceType != 2 || !isUUID(conversationID) { // CORTEX_TRAJECTORY_REFERENCE_TYPE_FORK
		return ""
	}
	return conversationID
}
