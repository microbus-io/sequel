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

package fixtures

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/microbus-io/errors"
	"github.com/microbus-io/sequel"
	"github.com/microbus-io/testarossa"
	"modernc.org/sqlite"
)

// TestErrors_UndefinedTableFromTheDatabase pins the classification against the error the database itself returns:
// a missing table, alone and inside a UNION ALL, is recognized, and a missing column or a bad qualifier is not.
func TestErrors_UndefinedTableFromTheDatabase(t *testing.T) {
	t.Parallel()
	assert := testarossa.For(t)
	ctx := context.Background()

	db := newTestDB(t)
	_, err := db.ExecContext(ctx, "CREATE TABLE present_table (id INT NOT NULL PRIMARY KEY)")
	assert.NoError(err)

	var n int
	err = db.QueryRowContext(ctx, "SELECT id FROM absent_table WHERE id=?", 1).Scan(&n)
	assert.True(sequel.IsUndefinedTableError(err), "a missing table: %v", err)

	rows, err := db.QueryContext(ctx,
		"SELECT id FROM present_table WHERE id=? UNION ALL SELECT id FROM absent_table WHERE id=?", 1, 1)
	if err == nil {
		for rows.Next() {
		}
		err = rows.Err()
		rows.Close()
	}
	assert.True(sequel.IsUndefinedTableError(err), "a missing table in a UNION ALL: %v", err)

	err = db.QueryRowContext(ctx, "SELECT absent_column FROM present_table WHERE id=?", 1).Scan(&n)
	assert.Error(err)
	assert.False(sequel.IsUndefinedTableError(err), "a missing column: %v", err)

	// PostgreSQL and CockroachDB report these with the undefined_table SQLSTATE, but every table they name exists.
	err = db.QueryRowContext(ctx, "SELECT f.id FROM present_table WHERE id=?", 1).Scan(&n)
	assert.Error(err)
	assert.False(sequel.IsUndefinedTableError(err), "a qualifier with no FROM-clause entry: %v", err)
	err = db.QueryRowContext(ctx, "SELECT present_table.id FROM present_table p WHERE p.id=?", 1).Scan(&n)
	assert.Error(err)
	assert.False(sequel.IsUndefinedTableError(err), "a table name hidden by its alias: %v", err)
	// SQLite reports this one as "no such table: f", the very text of a missing table, so it is taken for one there
	err = db.QueryRowContext(ctx, "SELECT f.* FROM present_table WHERE id=?", 1).Scan(&n)
	assert.Error(err)
	assert.Equal(db.DriverName() == "sqlite", sequel.IsUndefinedTableError(err), "a qualified star with no FROM-clause entry: %v", err)
}

// TestErrors_DuplicateKeyFromTheDatabase pins the classification against the error the database itself returns, for
// every way a statement can duplicate a key, and for the violations and name clashes that are not one.
func TestErrors_DuplicateKeyFromTheDatabase(t *testing.T) {
	t.Parallel()
	assert := testarossa.For(t)
	ctx := t.Context()

	db := newTestDB(t)
	driverName := db.DriverName()
	for _, stmt := range []string{
		"CREATE TABLE dup_parent (a INT NOT NULL, b INT NOT NULL, u INT NOT NULL UNIQUE, x INT NOT NULL, same INT NOT NULL, PRIMARY KEY (a, b))",
		"CREATE UNIQUE INDEX dup_parent_x ON dup_parent (x)",
		"INSERT INTO dup_parent (a, b, u, x, same) VALUES (1, 1, 1, 1, 7)",
		"INSERT INTO dup_parent (a, b, u, x, same) VALUES (2, 2, 2, 2, 7)",
		"CREATE TABLE dup_child (a INT NOT NULL, b INT NOT NULL UNIQUE, CONSTRAINT dup_fk FOREIGN KEY (a, b) REFERENCES dup_parent (a, b) ON UPDATE CASCADE)",
		"INSERT INTO dup_child (a, b) VALUES (1, 1)",
		"INSERT INTO dup_child (a, b) VALUES (2, 2)",
	} {
		_, err := db.ExecContext(ctx, stmt)
		assert.Must(assert.NoError(err))
	}

	const insert = "INSERT INTO dup_parent (a, b, u, x, same) VALUES (?, ?, ?, ?, 7)"
	_, err := db.ExecContext(ctx, insert, 1, 1, 9, 9)
	assert.True(sequel.IsDuplicateKeyError(err), "a primary key: %v", err)
	_, err = db.ExecContext(ctx, insert, 9, 9, 1, 9)
	assert.True(sequel.IsDuplicateKeyError(err), "a unique constraint: %v", err)
	_, err = db.ExecContext(ctx, insert, 9, 9, 9, 1)
	assert.True(sequel.IsDuplicateKeyError(err), "a unique index: %v", err)
	_, err = db.ExecContext(ctx, "UPDATE dup_parent SET u=? WHERE a=?", 1, 2)
	assert.True(sequel.IsDuplicateKeyError(err), "an update: %v", err)
	_, err = db.ExecContext(ctx, "CREATE UNIQUE INDEX dup_parent_same ON dup_parent (same)")
	assert.True(sequel.IsDuplicateKeyError(err), "a unique index over duplicates: %v", err)
	err = db.Transact(ctx, func(tx *sequel.Tx) error {
		_, err := tx.ExecContext(ctx, insert, 1, 1, 9, 9)
		return err
	})
	assert.True(sequel.IsDuplicateKeyError(err), "inside Transact: %v", err)
	if driverName == "sqlite" {
		_, err = db.ExecContext(ctx, "INSERT INTO dup_child (rowid, a, b) VALUES (1, 9, 9)")
		assert.True(sequel.IsDuplicateKeyError(err), "a rowid: %v", err)
	} else {
		// SQLite adds no constraint to an existing table, and enforces foreign keys only when asked to
		_, err = db.ExecContext(ctx, "ALTER TABLE dup_parent ADD CONSTRAINT dup_parent_same_c UNIQUE (same)")
		assert.True(sequel.IsDuplicateKeyError(err), "a unique constraint over duplicates: %v", err)
		_, err = db.ExecContext(ctx, "UPDATE dup_parent SET b=2 WHERE a=1")
		assert.True(sequel.IsDuplicateKeyError(err), "a cascade: %v", err)
		_, err = db.ExecContext(ctx, "INSERT INTO dup_child (a, b) VALUES (9, 9)")
		assert.Error(err)
		assert.False(sequel.IsDuplicateKeyError(err), "a foreign key: %v", err)
	}

	_, err = db.ExecContext(ctx, insert, 9, 9, 9, nil)
	assert.Error(err)
	assert.False(sequel.IsDuplicateKeyError(err), "a null: %v", err)
	_, err = db.ExecContext(ctx, "CREATE TABLE dup_parent (a INT)")
	assert.Error(err)
	assert.False(sequel.IsDuplicateKeyError(err), "a table that exists: %v", err)
	if driverName == "mssql" || driverName == "mysql" || driverName == "mariadb" {
		_, err = db.ExecContext(ctx, "CREATE TABLE dup_other (a INT NOT NULL, b INT NOT NULL, CONSTRAINT dup_fk FOREIGN KEY (a, b) REFERENCES dup_parent (a, b))")
		assert.Error(err)
		assert.False(sequel.IsDuplicateKeyError(err), "a constraint name that is taken: %v", err)
	}
}

// TestErrors_ConnectionErrorFromTheDatabase pins the classification against what the database and driver return:
// a statement's own failures are not connection errors, and a statement on a connection the server has killed is.
// SQLite has no connection to kill, and CockroachDB cancels a session rather than killing its connection, so on
// those only the first half runs.
func TestErrors_ConnectionErrorFromTheDatabase(t *testing.T) {
	t.Parallel()
	assert := testarossa.For(t)
	ctx := context.Background()

	db := newTestDB(t)
	_, err := db.ExecContext(ctx, "CREATE TABLE conn_table (id INT NOT NULL PRIMARY KEY)")
	assert.NoError(err)
	_, err = db.ExecContext(ctx, "INSERT INTO conn_table (id) VALUES (?)", 1)
	assert.NoError(err)
	_, err = db.ExecContext(ctx, "INSERT INTO conn_table (id) VALUES (?)", 1)
	assert.Error(err)
	assert.False(sequel.IsConnectionError(err), "a duplicate key: %v", err)
	var n int
	err = db.QueryRowContext(ctx, "SELECT id FROM absent_table WHERE id=?", 1).Scan(&n)
	assert.Error(err)
	assert.False(sequel.IsConnectionError(err), "a missing table: %v", err)

	// pgx's own sentinel, from a connection closed under a caller that reached it directly.
	if name := db.DriverName(); name == "pgx" || name == "cockroachdb" {
		conn, err := db.DB.Conn(ctx)
		assert.Must(assert.NoError(err))
		_ = conn.Raw(func(driverConn any) error {
			pgxConn := driverConn.(*stdlib.Conn).Conn()
			assert.NoError(pgxConn.Close(ctx))
			_, err = pgxConn.Exec(ctx, "SELECT 1")
			return nil
		})
		conn.Close()
		assert.Error(err)
		assert.True(sequel.IsConnectionError(err), "a statement on a closed pgx connection: %T %v", err, err)
	}

	var idQuery, kill string
	switch db.DriverName() {
	case "pgx":
		idQuery, kill = "SELECT pg_backend_pid()", "SELECT pg_terminate_backend(%d)"
	case "mysql", "mariadb":
		idQuery, kill = "SELECT CONNECTION_ID()", "KILL %d"
	case "mssql":
		idQuery, kill = "SELECT @@SPID", "KILL %d"
	default:
		return
	}
	// A pinned connection, because the pool would retry a dead one on a fresh connection and hide the error. The raw
	// one, because sequel.Conn reports the statements after the loss as sql.ErrConnDone, not the driver's shapes.
	conn, err := db.DB.Conn(ctx)
	assert.Must(assert.NoError(err))
	defer conn.Close()
	var id int64
	assert.Must(assert.NoError(conn.QueryRowContext(ctx, idQuery).Scan(&id)))
	_, err = db.ExecContext(ctx, fmt.Sprintf(kill, id))
	assert.Must(assert.NoError(err))
	// The server ends the session asynchronously, so the pinned connection may answer once more before it notices.
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err = conn.ExecContext(ctx, "SELECT 1")
		if err != nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	assert.Error(err, "the killed connection kept answering")
	assert.True(sequel.IsConnectionError(err), "a statement on a killed connection: %T %v", err, err)
}

// contentionTable makes a table with rows 1 and 2, for transactions to contend for.
func contentionTable(t *testing.T, db *sequel.DB) {
	t.Helper()
	assert := testarossa.For(t)
	for _, stmt := range []string{
		"CREATE TABLE contended (id INT NOT NULL PRIMARY KEY, n INT NOT NULL)",
		"INSERT INTO contended (id, n) VALUES (1, 0)",
		"INSERT INTO contended (id, n) VALUES (2, 0)",
	} {
		_, err := db.Exec(stmt)
		assert.Must(assert.NoError(err))
	}
}

// TestErrors_DeadlockFromTheDatabase pins the classification against the error of a real deadlock: two transactions
// that each update the row the other holds. SQLite locks no rows; TestErrors_SQLiteContention covers it.
func TestErrors_DeadlockFromTheDatabase(t *testing.T) {
	t.Parallel()
	assert := testarossa.For(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	db := newTestDB(t)
	if db.DriverName() == "sqlite" {
		t.Skip("SQLite locks no rows")
	}
	contentionTable(t, db)

	const update = "UPDATE contended SET n=n+1 WHERE id=?"
	var txs [2]*sequel.Tx
	for i := range txs {
		tx, err := db.BeginTx(ctx, nil)
		assert.Must(assert.NoError(err))
		defer tx.Rollback()
		_, err = tx.ExecContext(ctx, update, i+1)
		assert.Must(assert.NoError(err))
		txs[i] = tx
	}
	results := make(chan error, len(txs))
	for i, tx := range txs {
		go func() {
			_, err := tx.ExecContext(ctx, update, 2-i)
			_ = tx.Rollback() // Lets the other one through
			results <- err
		}()
	}
	victims := 0
	for range txs {
		if err := <-results; err != nil {
			victims++
			assert.True(sequel.IsLockContentionError(err), "a deadlock: %T %v", err, err)
			assert.False(sequel.IsConnectionError(err), "a deadlock: %T %v", err, err)
		}
	}
	assert.NotEqual(0, victims, "no deadlock")
}

// TestErrors_LockWaitTimeoutFromTheDatabase pins the classification against the error of a wait for a row lock that
// timed out. PostgreSQL and CockroachDB wait forever unless told otherwise, and then report lock_not_available,
// which is not taken for contention.
func TestErrors_LockWaitTimeoutFromTheDatabase(t *testing.T) {
	t.Parallel()
	assert := testarossa.For(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	db := newTestDB(t)
	var setTimeout string
	switch db.DriverName() {
	case "mysql", "mariadb":
		setTimeout = "SET SESSION innodb_lock_wait_timeout=1"
	case "mssql":
		setTimeout = "SET LOCK_TIMEOUT 200"
	default:
		t.Skip("no lock wait timeout of its own")
	}
	contentionTable(t, db)

	const update = "UPDATE contended SET n=n+1 WHERE id=?"
	holder, err := db.BeginTx(ctx, nil)
	assert.Must(assert.NoError(err))
	defer holder.Rollback()
	_, err = holder.ExecContext(ctx, update, 1)
	assert.Must(assert.NoError(err))
	waiter, err := db.BeginTx(ctx, nil)
	assert.Must(assert.NoError(err))
	defer waiter.Rollback()
	_, err = waiter.ExecContext(ctx, setTimeout)
	assert.Must(assert.NoError(err))
	_, err = waiter.ExecContext(ctx, update, 1)
	assert.Error(err)
	assert.True(sequel.IsLockContentionError(err), "a lock wait timeout: %T %v", err, err)
}

// TestErrors_SQLiteContention pins the classification against SQLite's own errors: a database file that another
// connection holds, a table that a statement of the same connection is reading, and a deadlock between two
// connections to a shared cache, where the driver waits for any other lock.
func TestErrors_SQLiteContention(t *testing.T) {
	t.Parallel()
	assert := testarossa.For(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	check := func(err error, code int, what string) {
		t.Helper()
		var liteErr *sqlite.Error
		if assert.True(errors.As(err, &liteErr), "%s: %v", what, err) {
			assert.Equal(code, liteErr.Code()&0xff, "%s: %v", what, err)
		}
		assert.True(sequel.IsLockContentionError(err), "%s: %v", what, err)
	}

	// SQLITE_BUSY
	file, err := sequel.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "busy.db")+"?_pragma=busy_timeout(1)")
	assert.Must(assert.NoError(err))
	defer file.Close()
	contentionTable(t, file)
	holder, err := file.BeginTx(ctx, nil)
	assert.Must(assert.NoError(err))
	defer holder.Rollback()
	_, err = holder.ExecContext(ctx, "UPDATE contended SET n=1")
	assert.NoError(err)
	_, err = file.ExecContext(ctx, "UPDATE contended SET n=2")
	check(err, 5, "a locked file")

	dsn, err := sequel.CreateTestingDatabase("sqlite", "", t.Name())
	assert.Must(assert.NoError(err))
	shared, err := sequel.Open("sqlite", dsn)
	assert.Must(assert.NoError(err))
	defer shared.Close()
	contentionTable(t, shared)
	_, err = shared.Exec("CREATE TABLE other (id INT)")
	assert.NoError(err)

	// SQLITE_LOCKED, within one connection
	conn, err := shared.Conn(ctx)
	assert.Must(assert.NoError(err))
	defer conn.Close()
	rows, err := conn.QueryContext(ctx, "SELECT id FROM contended")
	assert.Must(assert.NoError(err))
	assert.True(rows.Next())
	_, err = conn.ExecContext(ctx, "DROP TABLE contended")
	check(err, 6, "a table being read")
	assert.NoError(rows.Close())

	// SQLITE_LOCKED, between two connections to a shared cache: each waits for the other
	var n int
	var txs [2]*sequel.Tx
	for i := range txs {
		tx, err := shared.BeginTx(ctx, nil)
		assert.Must(assert.NoError(err))
		defer tx.Rollback()
		assert.NoError(tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM contended").Scan(&n))
		txs[i] = tx
	}
	_, err = txs[0].ExecContext(ctx, "INSERT INTO other (id) VALUES (1)")
	assert.NoError(err)
	results := make(chan error, len(txs))
	for i, stmt := range []string{"UPDATE contended SET n=1", "INSERT INTO other (id) VALUES (2)"} {
		go func() {
			_, err := txs[i].ExecContext(ctx, stmt)
			_ = txs[i].Rollback() // Lets the other one through
			results <- err
		}()
	}
	victims := 0
	for range txs {
		if err := <-results; err != nil {
			victims++
			check(err, 6, "a shared cache")
		}
	}
	assert.NotEqual(0, victims, "no deadlock")
}
