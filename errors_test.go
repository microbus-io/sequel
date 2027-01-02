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
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	stderrors "errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"strings"
	"syscall"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/microbus-io/errors"
	"github.com/microbus-io/testarossa"
	mssql "github.com/microsoft/go-mssqldb"
)

// The database/sql sentinels pass through untouched: they are routine control flow, and callers are
// entitled to compare them with == exactly as they would against database/sql. Everything else is wrapped
// with a stack trace (see the companion test), which is why the exemption must be pinned.
func TestErrors_SentinelsPassThroughUnwrapped(t *testing.T) {
	assert := testarossa.For(t)

	dsn, err := CreateTestingDatabase("sqlite", "", t.Name())
	assert.NoError(err)
	db, err := Open("sqlite", dsn)
	assert.NoError(err)
	defer db.Close()
	_, err = db.Exec("CREATE TABLE err_sentinel (k INT)")
	assert.NoError(err)

	var k int
	err = db.QueryRow("SELECT k FROM err_sentinel").Scan(&k)
	assert.True(err == sql.ErrNoRows, "ErrNoRows must remain ==-comparable, got %v", err) //nolint:errorlint // the identity comparison is the contract under test

	tx, err := db.Begin()
	assert.NoError(err)
	assert.NoError(tx.Rollback())
	assert.True(tx.Rollback() == sql.ErrTxDone, "ErrTxDone must remain ==-comparable") //nolint:errorlint // ditto
	assert.True(tx.Commit() == sql.ErrTxDone)                                          //nolint:errorlint // ditto
}

// Every non-sentinel operation error is wrapped with a stack trace at the API boundary, with the raw
// driver error intact underneath, so errors.Is/errors.As (and IsLockContentionError) see through the
// wrapper while the trace records where the failure surfaced.
func TestErrors_OperationErrorsCarryStackTrace(t *testing.T) {
	assert := testarossa.For(t)

	dsn, err := CreateTestingDatabase("sqlite", "", t.Name())
	assert.NoError(err)
	db, err := Open("sqlite", dsn)
	assert.NoError(err)
	defer db.Close()

	_, err = db.Exec("SELECT no_such_column FROM no_such_table")
	assert.Error(err)
	var traced *errors.TracedError
	assert.True(errors.As(err, &traced), "operation errors carry a stack trace, got %T", err)
	assert.Contains(err.Error(), "no_such_table", "the wrapper must not alter the error message")
}

// assertTextIsNotClassified checks that an error that has each text, but no driver's error in its chain, is not
// recognized by is: bare, traced, wrapped, joined, or quoted by another error's message.
func assertTextIsNotClassified(t *testing.T, is func(error) bool, texts []string) {
	t.Helper()
	assert := testarossa.For(t)
	for _, text := range texts {
		plain := stderrors.New(text)
		assert.False(is(plain), "bare: %s", text)
		assert.False(is(errors.Trace(plain)), "traced: %s", text)
		assert.False(is(fmt.Errorf("op failed: %w", plain)), "wrapped: %s", text)
		assert.False(is(errors.Join(stderrors.New("op failed"), plain)), "joined: %s", text)
		assert.False(is(fmt.Errorf("%w, %w", stderrors.New("op failed"), plain)), "one of two: %s", text)
		assert.False(is(errors.New("no user is named '%s'", text)), "quoted: %s", text)
	}
}

func TestErrors_IsLockContentionError(t *testing.T) {
	t.Parallel()
	assert := testarossa.For(t)

	// Driver-native typed errors classified by code (the primary path).
	assert.True(IsLockContentionError(&pgconn.PgError{Code: "40P01"}))  // PG deadlock
	assert.True(IsLockContentionError(&pgconn.PgError{Code: "40001"}))  // PG/CRDB serialization
	assert.False(IsLockContentionError(&pgconn.PgError{Code: "23505"})) // PG unique violation
	// A typed error is classified by its code alone, whatever its message says
	assert.False(IsLockContentionError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'restart transaction' for key 'PRIMARY'"}))
	assert.False(IsLockContentionError(&pgconn.PgError{Code: "23505", Message: `duplicate key value: (note)=(deadlock detected)`}))
	assert.False(IsLockContentionError(mssql.Error{Number: 2627, Message: "duplicate key value is (database is locked)"}))
	assert.True(IsLockContentionError(&mysql.MySQLError{Number: 1213}))  // MySQL deadlock
	assert.True(IsLockContentionError(&mysql.MySQLError{Number: 1205}))  // MySQL lock wait timeout
	assert.False(IsLockContentionError(&mysql.MySQLError{Number: 1062})) // MySQL duplicate entry
	assert.True(IsLockContentionError(mssql.Error{Number: 1205}))        // SQL Server deadlock
	assert.True(IsLockContentionError(mssql.Error{Number: 1222}))        // SQL Server lock timeout
	assert.False(IsLockContentionError(mssql.Error{Number: 2627}))       // SQL Server PK violation
	// Typed errors are also found through a wrapped chain.
	assert.True(IsLockContentionError(errors.Join(errors.New("op failed"), &pgconn.PgError{Code: "40P01"})))

	// The sentinel for contention raised on purpose, bare or wrapped.
	assert.True(IsLockContentionError(ErrLockContention))
	assert.True(IsLockContentionError(errors.Trace(ErrLockContention)))
	assert.True(IsLockContentionError(fmt.Errorf("injected: %w", ErrLockContention)))
	assert.True(IsLockContentionError(errors.Join(errors.New("op failed"), ErrLockContention)))
	assert.True(IsLockContentionError(fmt.Errorf("%w, %w", errors.New("op failed"), ErrLockContention)))
	assert.False(IsLockContentionError(errors.New(ErrLockContention.Error())))

	assert.False(IsLockContentionError(nil))
	assertTextIsNotClassified(t, IsLockContentionError, []string{
		"SQLITE_BUSY",
		"database is locked",
		"SQLITE_LOCKED",
		"database table is locked",
		"database is deadlocked",
		"Deadlock found",
		"Lock wait timeout",
		"deadlock detected",
		"deadlock victim",
		"was deadlocked",
		"Lock request time out",
		"restart transaction",
		"RETRY_SERIALIZABLE",
		"RETRY_WRITE_TOO_OLD",
		"database is locked (5) (SQLITE_BUSY)", // SQLite
		"Error 1213 (40001): Deadlock found when trying to get lock",              // MySQL
		"ERROR: deadlock detected (SQLSTATE 40P01)",                               // PostgreSQL
		"mssql: Transaction was chosen as the deadlock victim (1205)",             // SQL Server
		"ERROR: restart transaction: TransactionRetryWithProtoRefreshError (...)", // CockroachDB
	})
}

func TestErrors_IsUndefinedTableError(t *testing.T) {
	t.Parallel()
	assert := testarossa.For(t)

	// Driver-native typed errors classified by code.
	assert.True(IsUndefinedTableError(&pgconn.PgError{Code: "42P01"}))   // PG undefined table
	assert.False(IsUndefinedTableError(&pgconn.PgError{Code: "42703"}))  // PG undefined column
	assert.False(IsUndefinedTableError(&pgconn.PgError{Code: "40P01"}))  // PG deadlock
	assert.True(IsUndefinedTableError(&mysql.MySQLError{Number: 1146}))  // MySQL no such table
	assert.False(IsUndefinedTableError(&mysql.MySQLError{Number: 1054})) // MySQL unknown column
	assert.True(IsUndefinedTableError(mssql.Error{Number: 208}))         // SQL Server invalid object name
	assert.False(IsUndefinedTableError(mssql.Error{Number: 207}))        // SQL Server invalid column name
	// Typed errors are also found through a wrapped chain.
	assert.True(IsUndefinedTableError(errors.Join(errors.New("op failed"), &pgconn.PgError{Code: "42P01"})))
	// A typed error's code decides, whatever its message says.
	assert.False(IsUndefinedTableError(&pgconn.PgError{Code: "23505", Message: "no such table"}))
	// PostgreSQL and CockroachDB report a qualifier with no FROM-clause entry as 42P01 too, but no table is missing.
	assert.True(IsUndefinedTableError(&pgconn.PgError{Code: "42P01",
		Message: `relation "users" does not exist`, Routine: "parserOpenTable"}))
	assert.False(IsUndefinedTableError(&pgconn.PgError{Code: "42P01",
		Message: `missing FROM-clause entry for table "f"`, Routine: "errorMissingRTE"}))
	assert.False(IsUndefinedTableError(&pgconn.PgError{Code: "42P01",
		Message: `invalid reference to FROM-clause entry for table "users"`, Routine: "errorMissingRTE"}))
	assert.False(IsUndefinedTableError(&pgconn.PgError{Code: "42P01",
		Message: `fehlender Eintrag in FROM-Klausel für Tabelle »f«`, Routine: "errorMissingRTE"})) // Localized
	assert.False(IsUndefinedTableError(&pgconn.PgError{Code: "42P01",
		Message: `missing FROM-clause entry for table "f"`})) // No routine
	assert.False(IsUndefinedTableError(&pgconn.PgError{Code: "42P01",
		Message: `no data source matches prefix: f in this context`, Routine: "ResolveColumnItem"})) // CockroachDB
	assert.False(IsUndefinedTableError(&pgconn.PgError{Code: "42P01",
		Message: `no data source matches pattern: f.*`, Routine: "ResolveAllColumnsSelector"})) // CockroachDB
	assert.False(IsUndefinedTableError(&pgconn.PgError{Code: "42P01",
		Message: `no data source matches pattern: f.*`})) // No routine
	assert.True(IsUndefinedTableError(&pgconn.PgError{Code: "42P01",
		Message: `relation "nope" does not exist`, Routine: "NewUndefinedRelationError"})) // CockroachDB

	assert.False(IsUndefinedTableError(nil))
	assertTextIsNotClassified(t, IsUndefinedTableError, []string{
		"no such table",
		"Error 1146",
		"SQLSTATE 42P01",
		"Invalid object name",
		"SQL logic error: no such table: users (1)",               // SQLite
		"Error 1146 (42S02): Table 'db.users' doesn't exist",      // MySQL, MariaDB
		`ERROR: relation "users" does not exist (SQLSTATE 42P01)`, // PostgreSQL
		"mssql: Invalid object name 'users'. (208)",               // SQL Server
	})
}

// SQLite's missing table is told by the message of the driver's own error. Neither the text of an error that wraps
// another of SQLite's errors, nor the data that SQLite quotes in one, makes it a missing table.
func TestErrors_SQLiteUndefinedTable(t *testing.T) {
	t.Parallel()
	assert := testarossa.For(t)

	db := newSQLiteDB(t)
	_, err := db.Exec("CREATE TABLE present (id INT PRIMARY KEY, j TEXT)")
	assert.NoError(err)
	_, err = db.Exec("INSERT INTO present (id) VALUES (1)")
	assert.NoError(err)

	_, missing := db.Exec("INSERT INTO absent (id) VALUES (1)")
	assert.True(IsUndefinedTableError(missing), "%v", missing)
	assert.True(IsUndefinedTableError(fmt.Errorf("saving: %w", missing)), "%v", missing)
	assert.True(IsUndefinedTableError(errors.Join(errors.New("op failed"), missing)), "%v", missing)
	assert.False(IsUndefinedTableError(fmt.Errorf("saving: %v", missing)), "flattened: %v", missing) //nolint:errorlint // flattened on purpose

	_, duplicate := db.Exec("INSERT INTO present (id) VALUES (1)")
	assert.Error(duplicate)
	assert.False(IsUndefinedTableError(fmt.Errorf("no such table: %w", duplicate)))
	_, err = db.Exec(`SELECT "x"."no such table: y" FROM present`)
	assert.Contains(err.Error(), "no such table: y")
	assert.False(IsUndefinedTableError(err), "a column: %v", err)
	var v any
	err = db.QueryRow("SELECT json_extract('{}', ?)", "no such table: y").Scan(&v)
	if assert.Error(err) {
		assert.Contains(err.Error(), "no such table: y")
		assert.False(IsUndefinedTableError(err), "an argument: %v", err)
	}
}

func TestErrors_IsDuplicateKeyError(t *testing.T) {
	t.Parallel()
	assert := testarossa.For(t)

	assert.False(IsDuplicateKeyError(nil))

	// Driver-native typed errors classified by code.
	assert.True(IsDuplicateKeyError(&pgconn.PgError{Code: "23505"}))
	for _, code := range []string{"23502", "23503", "23514", "42P07", "42710", "40001"} {
		assert.False(IsDuplicateKeyError(&pgconn.PgError{Code: code}), "PostgreSQL %s", code)
	}
	for _, n := range []uint16{1062, 1586, 1761, 1762, 1859} {
		assert.True(IsDuplicateKeyError(&mysql.MySQLError{Number: n}), "MySQL %d", n)
	}
	for _, n := range []uint16{1048, 1050, 1061, 1213, 1452, 1826} {
		assert.False(IsDuplicateKeyError(&mysql.MySQLError{Number: n}), "MySQL %d", n)
	}
	for _, n := range []int32{2627, 2601, 1505} {
		assert.True(IsDuplicateKeyError(mssql.Error{Number: n}), "SQL Server %d", n)
	}
	for _, n := range []int32{515, 547, 1205, 1750, 2714} {
		assert.False(IsDuplicateKeyError(mssql.Error{Number: n}), "SQL Server %d", n)
	}
	// SQL Server's "could not create constraint" is decided by the error before it.
	assert.True(IsDuplicateKeyError(mssql.Error{Number: 1750, All: []mssql.Error{{Number: 1505}, {Number: 1750}}}))
	assert.False(IsDuplicateKeyError(mssql.Error{Number: 1750, All: []mssql.Error{{Number: 2714}, {Number: 1750}}}))
	// Typed errors are also found through a wrapped chain.
	assert.True(IsDuplicateKeyError(errors.Join(errors.New("op failed"), &pgconn.PgError{Code: "23505"})))
	// A typed error's code decides, whatever its message says.
	assert.False(IsDuplicateKeyError(&pgconn.PgError{Code: "22P02", Message: `invalid input: "Duplicate entry"`}))
	assert.False(IsDuplicateKeyError(&mysql.MySQLError{Number: 1366, Message: "Incorrect value: 'UNIQUE constraint failed'"}))
	assert.False(IsDuplicateKeyError(mssql.Error{Number: 245, Message: "Conversion failed: 'Cannot insert duplicate key'"}))

	assertTextIsNotClassified(t, IsDuplicateKeyError, []string{
		"UNIQUE constraint failed",
		"Error 1062",
		"Duplicate entry",
		"SQLSTATE 23505",
		"duplicate key value violates",
		"Cannot insert duplicate key",
		"a duplicate key was found",
		"constraint failed: UNIQUE constraint failed: users.email (2067)",                     // SQLite
		"Error 1062 (23000): Duplicate entry '1' for key 'users.PRIMARY'",                     // MySQL, MariaDB
		`ERROR: duplicate key value violates unique constraint "users_pkey" (SQLSTATE 23505)`, // PostgreSQL, CockroachDB
		"mssql: Violation of PRIMARY KEY constraint 'PK'. Cannot insert duplicate key (2627)", // SQL Server
	})
}

func TestErrors_IsConnectionError(t *testing.T) {
	t.Parallel()
	assert := testarossa.For(t)

	assert.False(IsConnectionError(nil))

	// Below the protocol: the pool's and the drivers' sentinels, and the socket.
	assert.True(IsConnectionError(driver.ErrBadConn))
	assert.True(IsConnectionError(sql.ErrConnDone))
	assert.True(IsConnectionError(io.EOF))
	assert.True(IsConnectionError(io.ErrUnexpectedEOF))
	assert.True(IsConnectionError(mysql.ErrInvalidConn))
	assert.True(IsConnectionError(pgconn.ErrConnClosed))
	assert.True(IsConnectionError(mssql.RetryableError{}))
	assert.True(IsConnectionError(syscall.ECONNRESET))
	assert.True(IsConnectionError(&net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}))
	assert.True(IsConnectionError(&pgconn.ConnectError{}))
	assert.True(IsConnectionError(mssql.StreamError{}))
	assert.True(IsConnectionError(fmt.Errorf("exec: %w", driver.ErrBadConn)), "through a wrapped chain")

	// The caller's own context is not the connection's, though a deadline satisfies net.Error.
	assert.False(IsConnectionError(context.Canceled))
	assert.False(IsConnectionError(context.DeadlineExceeded))
	assert.False(IsConnectionError(fmt.Errorf("timeout: %w", context.DeadlineExceeded)))

	// Typed server errors decide by their code.
	for _, code := range []string{"08000", "08001", "08003", "08004", "08006", "08007", "57P01", "57P02", "57P03", "57P05", "53300", "25006"} {
		assert.True(IsConnectionError(&pgconn.PgError{Code: code}), "PostgreSQL %s", code)
	}
	for _, code := range []string{"08P01", "22001", "23505", "54000", "40P01", "42P01"} {
		assert.False(IsConnectionError(&pgconn.PgError{Code: code}), "PostgreSQL %s", code)
	}
	for _, n := range []uint16{1040, 1053, 1290, 1836, 1927, 4031} {
		assert.True(IsConnectionError(&mysql.MySQLError{Number: n}), "MySQL %d", n)
	}
	for _, n := range []uint16{1062, 1153, 1213, 1366, 1406, 1146} {
		assert.False(IsConnectionError(&mysql.MySQLError{Number: n}), "MySQL %d", n)
	}
	for _, n := range []int32{233, 4060, 976, 983, 3906, 40197, 40501, 40613, 49918, 49919, 49920} {
		assert.True(IsConnectionError(mssql.Error{Number: n}), "SQL Server %d", n)
	}
	for _, n := range []int32{1205, 2627, 2628, 8152, 208} {
		assert.False(IsConnectionError(mssql.Error{Number: n}), "SQL Server %d", n)
	}
	// A typed error is classified by its code alone, whatever its message says.
	assert.False(IsConnectionError(&pgconn.PgError{Code: "23505", Message: "duplicate key value: (note)=(connection refused)"}))
	assert.False(IsConnectionError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'server has gone away' for key 'PRIMARY'"}))
	assert.False(IsConnectionError(mssql.Error{Number: 2627, Message: "duplicate key value is (transport-level error)"}))

	// What a driver reports as plain text is matched by the complete message of an error that wraps no other.
	for msg := range plainConnectionErrors {
		plain := stderrors.New(msg)
		assert.True(IsConnectionError(plain), "%s", msg)
		assert.True(IsConnectionError(errors.Trace(plain)), "traced: %s", msg)
		assert.True(IsConnectionError(fmt.Errorf("exec: %w", plain)), "wrapped: %s", msg)
		assert.True(IsConnectionError(errors.Join(errors.New("op failed"), plain)), "joined: %s", msg)
		assert.True(IsConnectionError(fmt.Errorf("%w, %w", errors.New("op failed"), plain)), "one of two: %s", msg)
		assert.False(IsConnectionError(errors.New("no user is named '%s'", msg)), "quoted: %s", msg)
		assert.False(IsConnectionError(errors.New(msg, errors.New("op failed"))), "the message of a wrapper: %s", msg)
		assert.False(IsConnectionError(errors.Join(context.Canceled, plain)), "beside a cancellation: %s", msg)
	}
	// A nil pointer in the chain, whose methods panic
	assert.False(IsConnectionError(fmt.Errorf("dial: %w", (*fs.PathError)(nil))))

	assertTextIsNotClassified(t, IsConnectionError, []string{
		"connection refused",
		"connection reset",
		"broken pipe",
		"a bad connection",
		"driver: bad connection",
		"unexpected EOF",
		"i/o timeout",
		"server closed the connection unexpectedly",
		"conn closed",
		"invalid connection",
		"server has gone away",
		"Lost connection to",
		"transport-level error",
		"dial tcp 127.0.0.1:5432: connect: connection refused",
		"read tcp 127.0.0.1:5432: read: connection reset by peer",
		"Lost connection to MySQL server during query",
	})
}

// unwritableConn is a connection that delivers what the server sent first and then fails to send anything.
type unwritableConn struct {
	net.Conn
	received *bytes.Reader
}

func (c unwritableConn) Read(b []byte) (int, error) { return c.received.Read(b) }
func (unwritableConn) Write([]byte) (int, error)    { return 0, syscall.EPIPE }
func (unwritableConn) Close() error                 { return nil }

// The MySQL driver reports a connection lost while it logs in as an unexported sentinel. This gets it from the driver
// itself, so that an upgrade that rewords it is noticed.
func TestErrors_MySQLConnectionLostAtLogin(t *testing.T) {
	t.Parallel()
	assert := testarossa.For(t)

	greeting := []byte("\x0a8.0.0\x00" + "\x01\x00\x00\x00" + "12345678\x00" + // Protocol, version, thread, scramble
		"\x00\x82" + "\x2d" + "\x02\x00" + "\x08\x00" + "\x15" + // Capabilities, charset, status, scramble length
		strings.Repeat("\x00", 10) + "123456789012\x00" + "mysql_native_password\x00")
	greeting = append([]byte{byte(len(greeting)), 0, 0, 0}, greeting...)
	mysql.RegisterDialContext("sequel-unwritable", func(context.Context, string) (net.Conn, error) {
		return unwritableConn{received: bytes.NewReader(greeting)}, nil
	})
	db, err := Open("mysql", "root:root@sequel-unwritable(server)/db")
	assert.Must(assert.NoError(err))
	defer db.Close()
	err = db.PingContext(t.Context())
	if assert.Error(err) {
		assert.Equal("bad connection", err.Error())
		assert.True(IsConnectionError(err))
	}
}

// The SQL Server driver flattens an error of the TLS handshake into text. This gets it from the driver itself, so that
// an upgrade that rewords it is noticed.
func TestErrors_SQLServerConnectionLostInTLSHandshake(t *testing.T) {
	t.Parallel()

	for reply, expected := range map[string]string{
		"":             "TLS Handshake failed: cannot read handshake packet: EOF",
		"\x12\x01\x00": "TLS Handshake failed: cannot read handshake packet: unexpected EOF",
	} {
		t.Run(expected, func(t *testing.T) {
			t.Parallel()
			assert := testarossa.For(t)

			listener, err := net.Listen("tcp", "127.0.0.1:0")
			assert.Must(assert.NoError(err))
			defer listener.Close()
			go func() {
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					readPacket := func() {
						header := make([]byte, 8)
						if _, err := io.ReadFull(conn, header); err == nil {
							_, _ = io.CopyN(io.Discard, conn, int64(header[2])<<8+int64(header[3])-8)
						}
					}
					readPacket() // PRELOGIN
					// The reply asks for encryption: VERSION at 11 of 6 bytes, ENCRYPTION at 17 of 1 byte, terminator
					_, _ = conn.Write([]byte("\x04\x01\x00\x1a\x00\x00\x01\x00" +
						"\x00\x00\x0b\x00\x06" + "\x01\x00\x11\x00\x01" + "\xff" + "\x10\x00\x00\x00\x00\x00" + "\x01"))
					readPacket() // The client's hello
					_, _ = conn.Write([]byte(reply))
					conn.Close()
				}
			}()
			db, err := Open("mssql", "sqlserver://sa:sa@"+listener.Addr().String()+"?encrypt=true&TrustServerCertificate=true")
			assert.Must(assert.NoError(err))
			defer db.Close()
			err = db.PingContext(t.Context())
			if assert.Error(err) {
				assert.Equal(expected, err.Error())
				assert.True(IsConnectionError(err))
			}
		})
	}
}
