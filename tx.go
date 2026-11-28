/*
Copyright (c) 2025-2026 Microbus LLC and various contributors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package sequel

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync"
	"sync/atomic"
	"time"

	"github.com/microbus-io/errors"
)

// Tx is an in-progress database transaction that shadows sql.Tx methods
// to apply virtual function expansion and placeholder conforming.
//
// When created by [DB.Transact], a Tx records the first statement error and short-circuits subsequent
// statements (returning that error without touching the database). This guarantees a transaction cannot
// commit partial state when a caller forgets to check a statement's error, and it surfaces a deadlock
// (rather than masking it as a later "COMMIT has no corresponding BEGIN" on some drivers) so Transact
// can retry. A Tx obtained from [DB.BeginTx] does not do this - its statement methods behave exactly
// like the underlying sql.Tx.
type Tx struct {
	*sql.Tx
	driverName string
	autoErr    bool          // set by Transact: record first statement error and short-circuit thereafter
	rtt        time.Duration // simulated round-trip delay, captured when the transaction began
	// mu guards err and the batch bookkeeping below. sql.Tx may be used from several goroutines - a watchdog
	// rolling back while the main path issues statements - and this shadow must be as safe.
	mu  sync.Mutex
	err error // first recorded statement error (autoErr mode only)
	// done is set only by a Commit/Rollback that returned nil; see finalize. Atomic to match sql.Tx, whose
	// own finalization is a CAS on an atomic.Bool so that concurrent Commit/Rollback is race-free.
	done atomic.Bool
	// ctx is the context the transaction began with, kept so Commit/Rollback - which take none of their own -
	// can parent their spans to the transaction. sql.Tx stores its context for the same reason.
	ctx context.Context
	t   *telemetry // observability snapshot taken when the transaction began (may be nil)
	// conn is the connection the transaction runs on, held by Transact on the pgx drivers so a [Batch] can
	// reach the driver connection and pipeline; nil otherwise, and Batch then sends statement by statement.
	conn *sql.Conn
	// unsentBatches counts batches queued on this transaction and not yet sent; Transact refuses to commit
	// while it is nonzero, since their statements would silently never run.
	unsentBatches int
	// batchMisuse is the first misuse of a batch that would silently drop a statement - one queued after Send -
	// which Commit refuses on whether or not the transaction records errors.
	batchMisuse error
	// openBatch is the batch whose results are being read, during which the transaction refuses every statement
	// but the batch's own (batchExecuting).
	openBatch      *BatchResults
	batchExecuting bool
}

// recordErr remembers the first statement error in Transact (autoErr) mode and returns err unchanged,
// so callers that do check the error see identical behavior.
func (tx *Tx) recordErr(err error) error {
	if err != nil && tx.autoErr {
		tx.mu.Lock()
		if tx.err == nil {
			tx.err = err
		}
		tx.mu.Unlock()
	}
	return err
}

// endedContext returns ctx's error in place of driver.ErrBadConn once ctx has ended. pgx reports a statement whose
// context ended before it was sent as driver.ErrBadConn. database/sql retries it outside a transaction and for a Stmt,
// and the retry returns ctx's error, but passes it through from a Tx's own statement methods.
func endedContext(ctx context.Context, err error) error {
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, driver.ErrBadConn) {
		return errors.Trace(ctx.Err())
	}
	return err
}

// batchRefuses reports whether an open batch's results bar a statement that is not the batch's own.
func (tx *Tx) batchRefuses() bool {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	return tx.openBatch != nil && !tx.batchExecuting
}

// shortCircuit reports the recorded error when the transaction has already failed in autoErr mode, and refuses
// any statement while a batch's results are open.
func (tx *Tx) shortCircuit() error {
	if tx.batchRefuses() {
		return tx.recordErr(errors.New("a statement cannot be issued while a batch's results are open"))
	}
	if tx.autoErr {
		return tx.Err()
	}
	return nil
}

// Err returns the first statement error recorded in Transact mode, or nil. Always nil for a Tx obtained
// from BeginTx.
func (tx *Tx) Err() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	return tx.err
}

// Exec shadows sql.Tx.Exec and conforms arg placeholders for the driver.
func (tx *Tx) Exec(query string, args ...any) (sql.Result, error) {
	if err := tx.shortCircuit(); err != nil {
		return nil, err
	}
	res, err := instrumentExec(tx.t, tx.rtt, context.Background(), lookupQuery(tx.driverName, query),
		func(_ context.Context, q string) (sql.Result, error) {
			return tx.Tx.Exec(q, args...)
		})
	return res, tx.recordErr(err)
}

// ExecContext shadows sql.Tx.ExecContext and conforms arg placeholders for the driver.
func (tx *Tx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if err := tx.shortCircuit(); err != nil {
		return nil, err
	}
	res, err := instrumentExec(tx.t, tx.rtt, ctx, lookupQuery(tx.driverName, query),
		func(ctx context.Context, q string) (sql.Result, error) {
			return tx.Tx.ExecContext(ctx, q, args...)
		})
	return res, tx.recordErr(endedContext(ctx, err))
}

// Query shadows sql.Tx.Query and conforms arg placeholders for the driver. It returns a [Rows], which
// embeds *sql.Rows so existing rows.Next()/rows.Scan()/rows.Err() call sites are unchanged. In Transact
// (autoErr) mode the returned Rows latches a mid-iteration Scan or streaming error into the transaction,
// so a closure that forgets rows.Err() cannot commit state read from a truncated result set.
func (tx *Tx) Query(query string, args ...any) (*Rows, error) {
	if err := tx.shortCircuit(); err != nil {
		return nil, err
	}
	rows, err := instrumentExec(tx.t, tx.rtt, context.Background(), lookupQuery(tx.driverName, query),
		func(_ context.Context, q string) (*sql.Rows, error) {
			return tx.Tx.Query(q, args...)
		})
	if err != nil {
		return nil, tx.recordErr(err)
	}
	return &Rows{Rows: rows, tx: tx}, nil
}

// QueryContext shadows sql.Tx.QueryContext and conforms arg placeholders for the driver. It returns a
// [Rows] (see Query) that latches row-iteration errors into the transaction in Transact (autoErr) mode.
func (tx *Tx) QueryContext(ctx context.Context, query string, args ...any) (*Rows, error) {
	if err := tx.shortCircuit(); err != nil {
		return nil, err
	}
	rows, err := instrumentExec(tx.t, tx.rtt, ctx, lookupQuery(tx.driverName, query),
		func(ctx context.Context, q string) (*sql.Rows, error) {
			return tx.Tx.QueryContext(ctx, q, args...)
		})
	if err != nil {
		return nil, tx.recordErr(endedContext(ctx, err))
	}
	return &Rows{Rows: rows, tx: tx}, nil
}

// QueryRow shadows sql.Tx.QueryRow and conforms arg placeholders for the driver. It returns a [Row], which
// embeds *sql.Row so existing QueryRow(...).Scan(...) call sites are unchanged. In Transact (autoErr) mode
// the Row latches its Scan/Err error into the transaction (except sql.ErrNoRows - see [Row]).
func (tx *Tx) QueryRow(query string, args ...any) *Row {
	if err := tx.shortCircuit(); err != nil {
		return &Row{shortErr: err}
	}
	return instrumentQueryRow(tx.t, tx.rtt, context.Background(), lookupQuery(tx.driverName, query), tx,
		func(_ context.Context, q string) *sql.Row {
			return tx.Tx.QueryRow(q, args...)
		})
}

// QueryRowContext shadows sql.Tx.QueryRowContext and conforms arg placeholders for the driver. It returns a
// [Row] (see QueryRow) that latches its error into the transaction in Transact (autoErr) mode.
func (tx *Tx) QueryRowContext(ctx context.Context, query string, args ...any) *Row {
	if err := tx.shortCircuit(); err != nil {
		return &Row{shortErr: err}
	}
	return instrumentQueryRow(tx.t, tx.rtt, ctx, lookupQuery(tx.driverName, query), tx,
		func(ctx context.Context, q string) *sql.Row {
			return tx.Tx.QueryRowContext(ctx, q, args...)
		})
}

// Prepare shadows sql.Tx.Prepare and conforms arg placeholders for the driver. It returns a [Stmt] bound
// to this transaction: in Transact mode an execution error is recorded and short-circuits later
// statements, exactly as for a statement issued through the Tx directly.
func (tx *Tx) Prepare(query string) (*Stmt, error) {
	// sql.Tx.Prepare is defined as PrepareContext(context.Background(), ...), so this loses nothing and
	// keeps one instrumented path.
	return tx.PrepareContext(context.Background(), query)
}

// PrepareContext shadows sql.Tx.PrepareContext and conforms arg placeholders for the driver. It returns a
// [Stmt] bound to this transaction (see Prepare).
func (tx *Tx) PrepareContext(ctx context.Context, query string) (*Stmt, error) {
	if err := tx.shortCircuit(); err != nil {
		return nil, err
	}
	pq := lookupQuery(tx.driverName, query)
	sqlStmt, err := instrumentExec(tx.t, tx.rtt, ctx, pq,
		func(ctx context.Context, q string) (*sql.Stmt, error) {
			return tx.Tx.PrepareContext(ctx, q)
		})
	if err != nil {
		return nil, tx.recordErr(err)
	}
	return &Stmt{Stmt: sqlStmt, pq: pq, tx: tx}, nil
}

// Stmt shadows sql.Tx.Stmt: it binds a statement prepared on the [DB] to this transaction. The returned
// [Stmt] is transaction-bound, so in Transact mode its execution errors are recorded and short-circuit
// later statements - a prepared statement is not an escape hatch from the no-partial-commit guarantee.
func (tx *Tx) Stmt(stmt *Stmt) *Stmt {
	return tx.StmtContext(context.Background(), stmt)
}

// StmtContext shadows sql.Tx.StmtContext (see Stmt).
func (tx *Tx) StmtContext(ctx context.Context, stmt *Stmt) *Stmt {
	if stmt.err != nil {
		return &Stmt{pq: stmt.pq, tx: tx, err: stmt.err}
	}
	if tx.batchRefuses() {
		// Binding may prepare on the connection, which an open batch's result set may still be using.
		return &Stmt{pq: stmt.pq, tx: tx, err: tx.shortCircuit()}
	}
	// The statement text was unpacked for the same pool, so it carries over; only the binding changes.
	return &Stmt{Stmt: tx.Tx.StmtContext(ctx, stmt.Stmt), pq: stmt.pq, tx: tx}
}

/*
Commit shadows sql.Tx.Commit so the COMMIT round trip is instrumented like any statement: it emits its own
span (nested under the transaction), records into sequel_query_duration as operation COMMIT, is classified
for sequel_lock_contention, and pays any simulated round-trip delay ([DB.SimulateRTT]). Classification
matters here because a serialization failure most often surfaces at commit on CockroachDB and on PostgreSQL
under SERIALIZABLE.

A call that answers [sql.ErrTxDone] never reaches the database, so it emits no span, records no duration,
and pays no delay. Return values are identical to sql.Tx throughout.

Behavior is otherwise unchanged, including in Transact mode: Transact decides whether to commit before
calling this, and a commit error is not recorded into [Tx.Err].

Commit refuses, without committing, while a [Batch] of the transaction is queued and not sent or its results are
not closed: committing then would drop its statements not yet run.
*/
func (tx *Tx) Commit() error {
	if err := tx.batchPending(); err != nil {
		return err
	}
	return tx.finalize("COMMIT", tx.Tx.Commit)
}

// batchPending reports a batch of this transaction that would be lost by committing now: one queued and never
// sent, or one whose results were never closed, whose unread statements would never run.
func (tx *Tx) batchPending() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.batchMisuse != nil {
		return tx.batchMisuse
	}
	if tx.unsentBatches > 0 {
		return errors.New("a batch was queued but never sent")
	}
	if tx.openBatch != nil {
		return errors.New("a batch's results were never closed")
	}
	return nil
}

// Rollback shadows sql.Tx.Rollback for the same reasons as [Tx.Commit], and handles an already-finalized
// transaction the same way. A rollback is a round trip whether or not anything went right, so it is
// instrumented while the transaction unwinds after a failure too.
func (tx *Tx) Rollback() error {
	tx.mu.Lock()
	open := tx.openBatch
	tx.mu.Unlock()
	if open != nil {
		// The transaction is ending, so its batch's results can no longer be read: rows scanned later would use
		// the type map of a connection back in the pool.
		open.abandon()
	}
	return tx.finalize("ROLLBACK", tx.Tx.Rollback)
}

// finalize runs Commit or Rollback, skipping the round trip, span and delay once the transaction is known
// to be over.
//
// Only a nil error may set done: sql.Tx.Commit reports a cancelled context from an early return that does
// *not* finalize, so marking done on any completed call would answer a later Rollback with ErrTxDone where
// database/sql would really have rolled back. Being conservative costs at most one extra ErrTxDone call,
// which is free.
func (tx *Tx) finalize(op string, run func() error) error {
	if tx.done.Load() {
		return sql.ErrTxDone
	}
	err := instrumentTxEnd(tx.t, tx.rtt, tx.ctx, tx.driverName, op, func() error { return plainCancellation(run()) })
	if err == nil {
		tx.done.Store(true)
	}
	// traceErr keeps ErrTxDone bare - whichever path answered it - so == comparisons keep working.
	return traceErr(err)
}

// Batch returns an empty [Batch] of statements to send to the database together within this transaction.
//
// From Send until the results are closed the transaction belongs to the batch: any other statement on it fails,
// and it does not commit. In a transaction run by [DB.Transact], a failed statement of the batch, or a failed scan,
// is recorded like any failed statement, so the transaction rolls back even if the error is ignored; a batch
// queued but never sent, or whose results are never closed, keeps the transaction from committing.
func (tx *Tx) Batch() *Batch {
	return &Batch{tx: tx}
}

// InsertReturnID executes an INSERT statement and returns the auto-generated ID for the named ID column.
// idColumn must be a plain identifier matching [A-Za-z_][A-Za-z0-9_]* - it is spliced into the statement
// on some drivers, so quoted or exotic column names are rejected rather than escaped.
func (tx *Tx) InsertReturnID(ctx context.Context, idColumn string, stmt string, args ...any) (int64, error) {
	if err := tx.shortCircuit(); err != nil {
		return 0, err
	}
	id, err := insertReturnID(ctx, tx, tx.driverName, idColumn, stmt, args...)
	return id, tx.recordErr(err)
}

// DriverName is the name of the driver: "mysql", "mariadb", "pgx", "cockroachdb", "mssql" or "sqlite".
func (tx *Tx) DriverName() string {
	return tx.driverName
}

// UnpackQuery expands virtual functions (e.g. NOW_UTC(), REGEXP_TEXT_SEARCH()) into
// driver-specific SQL expressions, and conforms arg placeholders
// to the syntax expected by the driver (e.g. ? to $1, $2 for PostgreSQL).
func (tx *Tx) UnpackQuery(query string) (string, error) {
	return unpackQuery(tx.driverName, query)
}
