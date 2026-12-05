package domain

import (
	"context"
	"database/sql"
	"fmt"
)

// WriteCoordinator borrows both pools. The owner closes them after all
// consumers have stopped.
type WriteCoordinator struct {
	writer, reader *sql.DB
	token          chan struct{}
}

func NewWriteCoordinator(writer, reader *sql.DB) *WriteCoordinator {
	return &WriteCoordinator{writer: writer, reader: reader, token: make(chan struct{}, 1)}
}

func (c *WriteCoordinator) Writer() *sql.DB { return c.writer }
func (c *WriteCoordinator) Reader() *sql.DB { return c.reader }

func (c *WriteCoordinator) WriteTx(ctx context.Context, fn func(*sql.Tx) error) error {
	select {
	case c.token <- struct{}{}:
		defer func() { <-c.token }()
	case <-ctx.Done():
		return fmt.Errorf("wait for unified write transaction: %w", ctx.Err())
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("wait for unified write transaction: %w", err)
	}
	return (&Store{db: c.writer}).transact(ctx, nil, fn)
}
