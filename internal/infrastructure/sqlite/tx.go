// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"database/sql"

	"github.com/subrewind/subrewind/internal/domain"
)

// TxManager implements domain.TxManager, handing the transaction to repositories
// through the context (the standard database/sql approach).
//
// The pool is capped at 1 connection: while a transaction is open it owns that
// only connection, and any call going straight through *sql.DB inside the
// transaction would wait forever. Repository methods that may run inside a
// transaction boundary must therefore take their executor from conn(ctx, db)
// (which returns the transaction when ctx carries one) and must pass the ctx
// given by WithTx down unchanged. Methods that do not go through conn may only
// be called outside transactions.
type TxManager struct{ db *sql.DB }

var _ domain.TxManager = TxManager{}

// NewTxManager expects a db opened by Open: WithTx depends on the single-connection
// pool configured there.
func NewTxManager(db *sql.DB) TxManager { return TxManager{db: db} }

// txKey is the context key carrying the transaction. An empty struct type so it
// cannot collide with keys from other packages.
type txKey struct{}

// sqlExecer is the method set shared by *sql.DB and *sql.Tx.
type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// conn returns the executor to use for this call: the transaction when ctx
// carries one, otherwise the pool.
func conn(ctx context.Context, db *sql.DB) sqlExecer {
	if tx, ok := ctx.Value(txKey{}).(*sql.Tx); ok {
		return tx
	}
	return db
}

// txInContext reports whether ctx already carries a transaction.
func txInContext(ctx context.Context) bool {
	_, ok := ctx.Value(txKey{}).(*sql.Tx)
	return ok
}

// WithTx runs fn inside a transaction: a nil return commits, any error rolls
// back. fn must pass the ctx it receives unchanged to every repository call it
// makes.
//
// When ctx already carries a transaction no new one is opened; the outer
// transaction is reused and the outermost WithTx owns commit/rollback — this
// lets the application layer nest transaction-aware sub-steps inside one use
// case without deadlocking.
//
// The transaction is bound to the given ctx: database/sql rolls back
// automatically when the HTTP request or job is cancelled. Avoid slow work in fn
// (probes, file reads) — every other database access queues for the duration.
func (m TxManager) WithTx(ctx domain.Context, fn func(domain.Context) error) error {
	if txInContext(ctx) {
		return fn(ctx)
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	// After a commit, Rollback returns ErrTxDone, which is harmless; this defer
	// only does real work when fn fails or ctx is cancelled.
	defer func() { _ = tx.Rollback() }()

	txCtx := context.WithValue(ctx, txKey{}, tx)
	if err := fn(txCtx); err != nil {
		return err
	}
	return tx.Commit()
}
