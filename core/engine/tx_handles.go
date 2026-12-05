package engine

import (
	"context"
	"database/sql"
)

// SQLiteHandles borrows pools owned by the composition root. Consumers must not
// close the pools or begin write transactions outside WriteTx.
type SQLiteHandles interface {
	Reader() *sql.DB
	Writer() *sql.DB
	WriteTx(context.Context, WriteTxFunc) error
}

// WriteTxFunc runs inside the coordinator's transaction.
type WriteTxFunc = func(*sql.Tx) error

// Publication callbacks run before publication in the same transaction.
// They must use only tx and must not reenter the coordinator or perform I/O.
type OnGroupCommitTx func(ctx context.Context, tx *sql.Tx, groupKey, groupInputDigest string) error
type OnDocCommitTx func(ctx context.Context, tx *sql.Tx, documentID, documentInputDigest string) error

// SessionMemory is a host-distilled lesson with gateway-verified archive entries.
type SessionMemory struct {
	Title            string   `json:"title"`
	Statement        string   `json:"statement"`
	WhyLearned       string   `json:"why_learned"`
	LessonType       string   `json:"lesson_type"`
	StateKey         string   `json:"state_key"`
	SourceMessageIDs []string `json:"source_message_ids"`
	SearchTerms      []string `json:"search_terms"`
}

// SessionMemoryPublisher publishes a lesson and its indexes using the caller's
// unified write transaction.
type SessionMemoryPublisher interface {
	PublishSessionMemoryTx(ctx context.Context, tx *sql.Tx, dataset, session, agent string, memory SessionMemory) (string, error)
}

const IngestKindMemory IngestKind = "memory"
