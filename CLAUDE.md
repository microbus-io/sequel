# Sequel Design Notes

This document captures the *why* behind sequel's less-obvious design decisions - the rationale that godoc
does not record. Sequel enhances `database/sql` with cross-driver SQL (virtual functions), schema
migration, ephemeral test databases, adaptive connection pooling, and retrying transactions across
MySQL, MariaDB, PostgreSQL, CockroachDB, SQL Server, and SQLite.

## Commit conventions

**Never run `git commit` without explicit approval.** Making an edit and recording it in history are
separate decisions, and the second belongs to the maintainer, who reviews working-tree changes before they
become commits. Finish the edit, report what changed, and stop - leave the result in the working tree and
wait to be asked. "Commit X" authorizes that commit only: it does not carry forward to later edits in the
same session, and it never implies `git push`. This overrides any default or tooling instruction to the
contrary.

**Do not add a `Co-Authored-By` trailer to commit messages**, for AI assistants or anyone else. No commit
in this repository's history carries one, and machine attribution is not wanted in the log. This likewise
overrides any tooling default.

When a commit *is* requested, match the existing style: a short imperative subject line, followed where the
change warrants it by a body explaining the *why* rather than restating the diff - see `Latch row-iteration
and Scan errors into Transact (sequel.Rows)` as the model. Commit to whatever branch is currently checked
out, whether that is `main` or a feature branch - do not create a new branch first, and do not switch away
from the current one. Choosing the branch is the maintainer's decision, already made by checking it out.

## Documentation

Four audiences, four homes. Put each piece of writing where its reader is, and never say the same thing
twice in two of them.

- **`CLAUDE.md`** - for an agent *working on* sequel. Cross-cutting design rationale lives here: why a
  decision was made, which alternatives were rejected and why, and invariants that span more than one file.
  Prefer this over a long comment whenever the reasoning is not tied to one specific line.
- **Godoc on exported packages, types, methods and functions** - for agents and users *using* sequel. State
  the contract, the guarantees, and the caveats a caller must know; not the internal reasoning behind them.
- **Other in-code comments** - for an agent working on sequel, at a spot where the location itself carries
  the information: a non-obvious invariant a future edit would break, an ordering that must be preserved, a
  subtlety of the lines immediately below. Keep them concise. If the point stands on its own away from the
  code, it belongs in `CLAUDE.md` instead; if the code already makes it obvious, it belongs nowhere.
- **`README.md`** - for agents and users using sequel. Task-oriented: what a feature does, how to call it,
  what to expect. No internals.

The usual failure mode is an essay in the source. Move the reasoning to `CLAUDE.md` and leave behind only
what a reader of that line actually needs.

**Never write "see CLAUDE.md" in code.** An agent working on sequel has already read this file; a pointer
back to it carries no information and dates the moment a heading is renamed. Either the comment says the
thing, or it says nothing and this file says the thing.

## Cross-driver timestamp precision (`NOW_UTC()`)

`NOW_UTC(p)` is contracted to return the current UTC timestamp **at exactly `p` fractional digits** on every
driver, `p` from 0 to 6, and `NOW_UTC()` is `NOW_UTC(3)`. Each expansion names the precision explicitly -
`UTC_TIMESTAMP(p)`, `CAST(... AS TIMESTAMP(p))`, `CONVERT(DATETIME2(p), ...)` - because no driver's native
clock is milliseconds: MySQL's `UTC_TIMESTAMP()` is whole seconds, PostgreSQL's `NOW()` microseconds, SQL
Server's `SYSUTCDATETIME()` 100 nanoseconds. SQLite's clock is milliseconds, so a `p` above 3 yields 3 there.

**The rule: a column must be at least as fine as the clock written into it.** Storing a finer value into a
coarser column **rounds it - upward roughly half the time** - so a value written as "now" can land up to half
a unit in the *future* of the instant it was generated. Code that writes `not_before = NOW_UTC()` and checks
`not_before <= NOW_UTC()` at once then sees the row as "not yet due". The store rounded; the comparison did not.
Generating at the column's precision makes the generated value, the stored value and every later comparison
round the same way; rounding is monotonic, so ordering is preserved and the phantom disappears.
`TestVF_NowUTCNeverAheadOfItsColumn` (fixtures) pins it for every precision: on PostgreSQL a microsecond
`NOW_UTC()` into `TIMESTAMP(3)` read ahead in 83 of its 200 writes.

**Why the default is 3, and do not raise it.** A coarser default is safe for every existing column (a finer
column stores a coarser value exactly); a finer one silently breaks every schema built for the old default -
`DATETIME(3)` and `DATETIME2(3)` columns, `sequel_migrations` among them. Milliseconds are also the finest
precision every driver can deliver, SQLite's clock included. A caller wanting microseconds asks with
`NOW_UTC(6)`, visibly, and declares `(6)` columns.

**`NOW_UTC(p)` truncates, never rounds.** The column rule above keeps a stored value consistent with later
`NOW_UTC(p)` of the same precision, but a rounded clock is still up to half a unit ahead of *every finer clock*:
`NOW_UTC(6)`, an application's `time.Now()`, a finer column written at the same moment. A truncated one is never
ahead of any of them, so "written now" is always "due now" whatever it is compared with; the price is being up to
one unit early rather than half a unit either way, and early is the harmless direction for leases and expiry. It
also makes every driver agree: MySQL's `UTC_TIMESTAMP(p)` and SQLite's `SUBSTR` already truncated, while
PostgreSQL's `CAST(... AS TIMESTAMP(p))`, CockroachDB's, and SQL Server's `CONVERT(DATETIME2(p), ...)` round half
up. Those three move the clock back half a unit before the cast (`- INTERVAL '500 microseconds'`,
`DATEADD(NANOSECOND, -500000, ...)` at p=3), which turns half-up rounding into truncation, ties included; every
half unit down to p=6's 500 ns is a whole number of `SYSUTCDATETIME()`'s 100 ns ticks. The shift must be exactly
half a unit and the cast must stay half-up: a cast that rounded half to even would be off at ties.
`TestVF_NowUTCNeverAheadOfTheClock` (fixtures) stores `NOW_UTC(p)` in a microsecond column and checks it against a
`NOW_UTC(6)` read right after.

**`DATE_ADD_MILLIS` adds its milliseconds exactly to a `NOW_UTC(p)` of any precision**, so it needs no precision
of its own. PostgreSQL, CockroachDB and MySQL return a finer type than the base (`timestamp`, `DATETIME(6)`), and
SQLite always prints three digits. SQL Server's `DATEADD` instead returns its base's type and **rounds the interval
to it**: on a `DATETIME2(0)` base, 1500 ms added 2000 and 400 added nothing, so a lease written as `NOW_UTC(0)` plus
400 ms expired as it was written. `mssqlDateAddMillis` therefore widens a `NOW_UTC` of fewer than three digits to
`DATETIME2(7)` first. It does not widen every base: a cast to `DATETIME2` would drop a `DATETIMEOFFSET` column's
offset, and a coarse column as the base keeps rounding the interval to its own precision, as storing the result back
into it would. `TestVF_DateAddMillisToNowUTCIsExact` pins the `NOW_UTC` case.

**On SQLite every `p` prints three fractional digits**, because a timestamp there is text and compares as text:
`'...:01.000' > '...:01'`, so a `DATE_ADD_MILLIS` result (always `%f`, three digits) built from a shorter
`NOW_UTC(0)` read as not yet due for up to a second after it was. A `p` below 3 is a `SUBSTR` of the `%f` text,
truncated, which is never ahead of the clock, and padded back to three digits with zeros. The
`DATE_ADD_MILLIS(NOW_UTC(p), ?)` subtests of `TestVF_NowUTCNeverAheadOfItsColumn` pin it.

**On SQL Server, two `NOW_UTC()` calls in one statement can differ**, and that is left alone. SQL Server does not
promise that two `SYSUTCDATETIME()` calls in a statement read the clock once: on 2019, 45 of some 390,000 statements
came out 10 to 20 ms apart. The other engines fix the time for the statement (MySQL, MariaDB, SQLite) or the transaction
(PostgreSQL, CockroachDB). Rejected:

- **`GETUTCDATE()`** makes no such promise either, and its 3 ms precision cannot give `NOW_UTC(6)`.
- **The transaction's begin time** (`sys.dm_tran_active_transactions`) is a local `datetime` of the same precision,
  needs a server-level permission, and is stale late in a long transaction, which would shorten a lease.
- **A `DECLARE @now` ahead of the statement** cannot serve a `DEFAULT`, a `CHECK` or a view, and `NOW_UTC` would no
  longer be a plain in-place expansion. Too many special cases for so rare a gap.
- **Binding the time from Go** uses each application server's clock, so skew between replicas would reach leases.

A test that compares two `NOW_UTC` calls must therefore allow for a tick between them on SQL Server.
`TestVF_DateAddMillisToNowUTCIsExact` measures a mismatch again, since a rounding bug misses every time.
`TestVF_NowUTCTruncatesInOneStatement` allows a few outliers instead, since a bug there can miss in only a few percent
of its samples, which measuring again would hide.

## PostgreSQL sessions are pinned to UTC (`pinSessionTimeZoneUTC`)

`NOW_UTC()` on PostgreSQL is built on `NOW() AT TIME ZONE 'UTC'`, a zone-less `timestamp` holding UTC wall time.
Written into or compared with a `TIMESTAMPTZ` it is converted through the session's `TimeZone`, so on a
server, database or role whose default is not UTC every stored instant is off by the offset (and by a
different offset across a DST change). `TIMESTAMP` columns, sequel's own `sequel_migrations` included, are
correct on any session. So `normalizeDriverAndDSN` adds `timezone=UTC` to every pgx and CockroachDB DSN.

- **Do not change `NOW_UTC()` to return `timestamptz` instead.** That fixes `TIMESTAMPTZ` columns and breaks
  every `TIMESTAMP` column on a non-UTC session, which then stores local wall time.
- **A startup parameter, not an `AfterConnect` `SET`.** It travels in the startup message, so it costs no
  round trip, reaches every pooled connection, and keeps the DSN a plain string (the singleton key and the
  testing-database bookkeeping are both keyed on it). Client startup parameters outrank database and role
  defaults, so the pin wins over `ALTER DATABASE/ROLE ... SET timezone`. CockroachDB accepts it as a session
  variable too.
- **A caller's own time zone is kept**, by decision: the one party that named a zone meant it, and the
  recommended `TIMESTAMP` columns are unaffected either way. Detection runs on `pgx.ParseConfig`, so it
  sees the environment (`PGTZ` -> `timezone`, `PGOPTIONS` -> `options`) and service files exactly as the
  driver will. GUC names are case-insensitive, so `TimeZone=` counts; and pgx sends case-variant
  duplicates in map order, so a pin beside a caller's `TimeZone=` would win on some connections and lose
  on others. An `options` value that sets `timezone` (`optionsTimeZonePattern`) counts: PostgreSQL applies
  `options` before the other startup parameters, so a `timezone=UTC` beside it would silently override the
  caller. (CockroachDB applies them the other way round; leaving `options` alone is right on both.)
- **The parse at `Open` is a snapshot.** The pgx stdlib parses the DSN again for every new connection, so a
  DSN that fails now (a certificate or service file mounted after startup) may connect later. On a parse
  failure the decision falls back to the text and the environment, erring towards the caller: any
  `timezone` in the DSN, `PGTZ`, or a `timezone` in `PGOPTIONS` leaves it alone. A name from
  `stdlib.RegisterConnConfig` (`registeredConnConfigN`) is a registry key and is never rewritten; its
  `RuntimeParams` are the caller's.
- **The rewrite must mirror the driver's parser.** A keyword DSN is prepended to, because a trailing
  unquoted backslash would escape an appended separator. For a URL, pgconn takes everything before an `@`
  that precedes the first `/` as userinfo, so a raw `?` in a password does not start the query; and it
  rejects an empty query pair, so a DSN ending in `?` or `&` gets no extra separator.
  `TestDB_PinSessionTimeZoneUTC` re-parses every rewrite and checks nothing but `timezone` changed.
- `TestTimeZone_NowUTCSurvivesANonUTCDatabase` (fixtures) sets the testing database's default to
  `America/Los_Angeles`, proves a raw `sql.Open` session sees it, then checks a sequel session is UTC and
  `NOW_UTC()` round-trips through both column types. Measure a `TIMESTAMPTZ` against `NOW()`, never
  against `NOW_UTC()`: the comparison converts both through the same session zone and the error cancels.
  It skips on CockroachDB, where a database default does not reach the root user the suite connects as.

## Timeouts are the caller's

Sequel sets no connect, read or write timeout on any driver; a statement is bounded by its context. MySQL and MariaDB
once had `timeout=4s`, `readTimeout=8s` and `writeTimeout=8s` forced over the DSN's own values. The driver's
`readTimeout` is a deadline on each read, so it capped how long the server could stay silent, which is how long any
statement could run: a lock wait under InnoDB's 50s default, a large `DELETE`, a migration's index build. Past it the
driver drops the connection and returns `invalid connection`, which `IsConnectionError` reports as a lost link while
the server is still running the statement. An autocommit write could commit after its caller retried it, and a DDL
could finish after `Migrate` recorded it failed, so every later run failed on "already exists". A context ends the
statement the same way on the wire (the driver closes the connection), but the limit is the caller's and the error
says so. A vanished server is still found by TCP keepalive, which every driver's dialer enables. The dial timeout went
too: a deadline in the caller's context already bounds the dial, and the OS bounds it otherwise.

Do not add a timeout default back on one driver; PostgreSQL and SQL Server never had one from sequel. `parseTime=true`
stays forced, because sequel's time handling needs it, and is set as `cfg.ParseTime`: a known key written through
`cfg.Params` comes out of `FormatDSN` twice, the later one winning, which is how the DSN's timeouts were overridden.
SQLite's `busy_timeout` default is a lock wait, not an I/O deadline, and yields to the DSN's. `TestDB_MySQLTimeoutsAreTheCallers`
pins it.

## Virtual functions are not expanded inside strings or comments

`expandOnce` skips string literals, quoted identifiers and comments (`skipNonCode`), and looks for a call only at the
start of an identifier. It once matched names anywhere, so `INSERT ... VALUES ('use NOW_UTC() here')` was stored
rewritten on MySQL and became broken SQL elsewhere. A PostgreSQL dollar-quoted body is the exception, deliberately: it
is a function's SQL, a migration may rely on `NOW_UTC()` inside one, and skipping it would leave the call to fail when
the function runs. The placeholder conformer skips those bodies all the same, since a `?` there is never a parameter of
the statement being sent. `TestVF_NotExpandedInsideStringsOrComments` and `TestVF_StringLiteralIsData` pin it.

**Every scanner of SQL text uses `skipNonCode`**: finding a call's closing parenthesis (`findBalancedClose`), splitting
its arguments (`topLevelCommas`, and `topLevelIn` for `REGEXP_TEXT_SEARCH`), conforming placeholders, and splitting and
reading migrations. The argument scanners once skipped only `'` and `"`, so a `)` in a comment closed the call early and
the expansion landed inside the comment, and a backslash-escaped MySQL quote ran a string past its end. An argument
that ends in a line comment (`--`, or MySQL/MariaDB `#`) keeps its newline (`trimArg`), or the comment would swallow whatever the expansion writes
after the argument. On MySQL and MariaDB a `--` is a comment only before whitespace (`1--1` is arithmetic) and `#` is
one too, which `skipNonCode` follows. `TestVF_ArgumentsFollowTheLexer` and `TestVF_MySQLCommentRules` pin it.

**Block comments nest on PostgreSQL, CockroachDB and SQL Server**, and `skipNonCode` counts their depth there; MySQL and
SQLite end a comment at its first `*/`. Ended at the first `*/` everywhere, `/* a /* b */ ? */ ?` numbered the
commented-out `?` as `$1`, and a nested comment holding a line-ending `;` split a migration. SQL Server's Go driver
nests too (`internal/querytext`), which matters as much as the server: the conformer must skip what the driver skips.
`TestVF_NestedBlockComments` pins it. Telemetry's table extraction (`maskNonCode`) and SQL Server's `OUTPUT INSERTED`
injection (`injectOutputInserted`) read SQL through `skipNonCode` too; the first once took a `FROM` inside a string
literal and put the data that followed into the span name, and the second injected `OUTPUT` into a comment that held
the word `SELECT`, so the insert ran and returned no ID.

## An expansion keeps its arguments in the order they were written

MySQL, MariaDB and SQLite bind bare `?` in text order, and PostgreSQL and CockroachDB number `?` after expansion, so on
all five an expansion that swaps two arguments swaps their binds - silently, with values of the same type.
`DATE_DIFF_MILLIS` did exactly that on MySQL (`TIMESTAMPDIFF(MICROSECOND, b, a)`), and `DATE_DIFF_MILLIS(?, ?)` came
back with its sign flipped; it is now negated instead (`-TIMESTAMPDIFF(MICROSECOND, a, b)`). SQL Server is the
exception that may reorder, because its placeholders are numbered before expansion (below). `REGEXP_TEXT_SEARCH`
cannot keep its order - every engine's match puts the columns first - so its columns must not hold a `?`, which the
README states. `TestVF_ArgumentsKeepTheirOrder` checks the order of every two-argument function on the five drivers.

## SQL Server numbers placeholders before expansion

On PostgreSQL, `?` becomes `$1, $2, ...` *after* virtual functions expand; on SQL Server it happens *before*
(`newPreparedQuery`), so a handler sees `$N` in its arguments and may reorder or repeat them. Two built-ins need
that, and neither can be written correctly against bare `?`:

- **`LIMIT_OFFSET(limit, offset)`** expands to `OFFSET <offset> ROWS FETCH NEXT <limit> ROWS ONLY`. With bare `?`
  the driver binds in text order, so the caller's limit went to `OFFSET` and the offset to `FETCH` - silently the
  wrong page. A scalar subquery cannot fix it: `OFFSET` and `FETCH` are separate expressions, each allowing only a
  subquery with no outer references, so neither can hand a value to the other.
- **`DATE_ADD_MILLIS`** has to reference its milliseconds twice (below), and a bare `?` referenced twice is consumed
  twice, misaligning every later placeholder.

`go-mssqldb`'s `mssql` driver - the one sequel opens - accepts `$N` as an ordinal alongside `?`
(`internal/querytext`), turning both into `@pN`, so `$N` may appear in any order and any number of times. That is
what lets a handler stay a plain text expander: it does not need to know its own bind index, which it could not.

Two consequences carry the safety:

- **The conformer must skip what the driver skips.** The driver ignores a `?` in quotes, comments and
  `[bracketed identifiers]` (with `]]` as an escaped bracket). Before, sequel left SQL Server's `?` alone and the
  driver numbered them; now sequel numbers them, so a `?` it numbered inside a comment would shift every later
  ordinal. `conformPlaceholders` therefore skips comments on PostgreSQL and SQL Server and brackets on SQL Server
  only - on PostgreSQL `arr[?]` is an array subscript and must be numbered. On PostgreSQL it also skips dollar-quoted
  bodies (`$tag$ ... $tag$`), where `?` is jsonb's key-exists operator in a function's SQL, and honours a backslash
  escape inside an `E'...'` string. The region rules live in one place, `skipNonCode` (`sqllex.go`), which the
  virtual-function scanner shares.
- **A handler must not introduce a `?` on SQL Server.** The ordinals are fixed before it runs, so a new bare `?`
  would collide with `$1` (the driver numbers bare `?` from 1, independently of `$N`). Re-conforming the expansion
  and finding a change means one was introduced, and the statement fails to unpack rather than binding the wrong
  arguments. On PostgreSQL, conforming after expansion still numbers such a `?` in text order. The built-ins only
  pass their arguments' placeholders through, so this constrains custom functions only.

## SQL Server intervals past `int` (`DATE_ADD_MILLIS()`)

`DATEADD` takes its number as an `int`, so `DATEADD(MILLISECOND, ms, base)` fails with an arithmetic overflow
for any interval past 2^31-1 ms - about 24.8 days. That is well inside normal use: a 30-day retention purge or a
30-day sleep. `DATE_DIFF_MILLIS` has no such limit, because it uses `DATEDIFF_BIG`. There is no `DATEADD_BIG`, so the
interval is split into whole hours plus a remainder under an hour,
`DATEADD(MILLISECOND, CAST(ms AS BIGINT) % 3600000, DATEADD(HOUR, CAST(ms AS BIGINT) / 3600000, base))`, and each part
fits in an `int` across the whole `DATETIME2` range. Hours rather than days is not a time-zone concern, since
`DATEADD` on `DATETIME2` is zone-free and a day there is always 24h; it simply removes the question. Integer division
truncates toward zero and `%` takes the sign of the dividend, the same in T-SQL as in Go, so negative intervals split
correctly. The `CAST` makes `%` legal for a float argument.

The split references `ms` twice, which is safe only because placeholders are numbered before expansion (above). An
earlier version bound `ms` once in a scalar subquery instead, which SQL Server rejects inside an aggregate, a
`GROUP BY`, a `DEFAULT` or a `CHECK`; numbered placeholders removed the need for it.

An integer literal is split in Go, and is left as a single `DATEADD` only under an hour. The cutoff is not the `int`
range, because SQL Server's `DATEADD(MILLISECOND, -2147483648, ...)` overflows `DATETIME2` although its argument fits
in an `int` - found by `TestVF_DateMillisExact`, which checks exact results at both `int` limits.

## CockroachDB adds milliseconds, not days (`DATE_ADD_MILLIS()`)

CockroachDB has no `MAKE_INTERVAL`, so its `DATE_ADD_MILLIS` multiplies `INTERVAL '1 millisecond'`. That interval is
held in nanoseconds and **saturates silently past about ±292 years**. Scaling a `DECIMAL` number of days instead was
tried and is exact at any range, but an interval's days are calendar days: added to a `TIMESTAMPTZ` in a session whose
time zone the caller chose (sequel keeps it, see the UTC pin), they follow daylight saving time, so 24 hours across the
change landed an hour off. A sentinel centuries away is rarer than a lease across a daylight-saving change, so
milliseconds won. `TestVF_DateAddMillisIgnoresDaylightSaving` and `TestVF_DateAddMillisCenturies` (250 years) pin
both sides. SQL Server splits into hours, not days, for the same reason.

## Virtual functions are tested for accuracy, with binds

Every virtual function has a fixture that checks *results*, not just that the expansion runs, and passes its
arguments as binds with binds on both sides. The `LIMIT_OFFSET` swap went unnoticed because its fixture passed only
literals, and a literal cannot reveal a bind-order bug. Keep that shape when adding a function or a dialect: exact
values where the engine allows them (`tsLiteral` gives a fixed base for date arithmetic), argument values that differ
from each other so a swap changes the answer, and the edge values of any limit the expansion works around.

## Cross-driver JSON extraction (`JSON_FIELD()`)

`JSON_FIELD(col, '$.path')` pulls one field out of a JSON column. The interesting question was never the
syntax - every engine has an extractor - but **which contract all four can actually keep**, because each one
returns a different thing for the same document.

The contract chosen is `->>` semantics: a JSON string comes back **unquoted**, an object or array comes back
as its **JSON text**, a number or boolean comes back as its text form, and a JSON `null` *or* a missing path
comes back as **SQL NULL**. That is the strongest contract every dialect can reach; the alternative (return
raw JSON text for everything, so strings arrive quoted) is *not* reachable, because SQL Server's `JSON_VALUE`
hands back unquoted scalars and has no mode that re-quotes them.

Two dialects need work to keep it, and both are the kind of thing this library exists to absorb:

- **MySQL is the only engine that breaks the null rule.** `JSON_UNQUOTE(JSON_EXTRACT(doc, '$.x'))` on a JSON
  `null` returns the four-character *string* `'null'`, not SQL NULL - while PostgreSQL `#>>`, SQLite
  `json_extract` and SQL Server `JSON_VALUE` all return NULL. The expansion therefore guards with
  `CASE WHEN JSON_TYPE(...) = 'NULL' THEN NULL ELSE JSON_UNQUOTE(...) END`. This matters more than it looks:
  a JSON `null` is a common tombstone encoding (marking a deleted field in a stored document), so an engine
  that silently turns it into the string `"null"` corrupts a delete into a write.
- **SQL Server has no single function that spans the types.** `JSON_VALUE` sees scalars and returns NULL for
  an object/array; `JSON_QUERY` sees objects/arrays and returns NULL for a scalar. Neither alone is the
  contract, so the expansion is `COALESCE(JSON_QUERY(...), JSON_VALUE(...))`.

### The SQL Server 4000-character ceiling on scalars

`JSON_VALUE` returns `NVARCHAR(4000)` and yields **NULL** (in lax mode) for a scalar longer than that. So on
SQL Server - and only there - a JSON *string* over 4000 characters reads back as NULL. Objects and arrays are
unaffected: they take the `JSON_QUERY` branch, which is `NVARCHAR(MAX)`. This is why `JSON_QUERY` is written
*first* in the `COALESCE`: it confines the ceiling to scalars instead of letting a NULL from an oversized
scalar shadow an object that would have extracted fine.

The ceiling is not fixable inside a virtual function. Lifting it requires
`OPENJSON(col, '$.parent') WITH (field NVARCHAR(MAX) '$.field')`, which is a **rowset**, not a scalar
expression - a different *statement shape* than a macro that must expand in place inside a `SELECT` list or a
`WHERE` clause. A correlated scalar subquery over `OPENJSON` would technically fit, but it parses the document
per row and needs a `COLLATE Latin1_General_BIN2` on the key comparison (JSON keys are case-sensitive; SQL
Server's default collation is not), which is a large tax to levy on every driver's use of the function for one
engine's edge case. So the limit is **documented and pinned by a test** (`fixtures/vf_test.go`,
`TestVF_JSONFieldLongScalar`, which asserts NULL on mssql and the full value everywhere else) rather than
papered over. Callers who need large scalars on SQL Server should select the whole column and extract in Go.

### Why the path must be a literal, and the column must not hold a placeholder

The path cannot be a `?` placeholder: PostgreSQL needs it as a `text[]` of keys (`'{"a","b"}'`) and SQL Server
needs it split across two functions, so it has to be **known at expansion time**, not at bind time. It is
parsed into elements and then **re-rendered canonically** rather than passed through, so only the validated
subset ever reaches the database - and the accepted charset for a member name is deliberately narrow
(`[A-Za-z_][A-Za-z0-9_]*`, plus `[0]` array indexes). That narrowness is what makes it safe to splice the path
into a SQL string literal on four dialects without per-dialect escaping rules: a quote or a bracket in a path
is rejected at expansion, not escaped.

### The `$` root is optional

Because the path is parsed and re-rendered per dialect (PostgreSQL's `#>>` takes an array of keys, not a path
string), the conventional JSONPath `$` **carries no information the function does not already supply itself**:
it is validated, discarded, and then re-emitted by us. So `'$.name'` and `'name'` are the same path. The `$` is
*accepted* because three of the four engines spell paths that way natively (MySQL `JSON_EXTRACT`, SQLite
`json_extract`, SQL Server `JSON_VALUE`), and a path copied out of their documentation must not be rejected. It
is *optional* because demanding a token we then throw away is ceremony. `TestVF_JSONFieldRootOptional` pins the
equivalence on every driver.

Separately, the MySQL expansion references the **column expression twice**, so it must not itself contain a `?`
there - a bound argument would be consumed twice and misalign every later placeholder. (SQL Server references it
twice too, but its placeholders are numbered before expansion, so a repeated `$N` is harmless.) Columns don't
normally carry binds, so this is a documented constraint rather than an enforced one.

## Transactions: `DB.Transact`

`BeginTx` returns a `Tx` that is a thin shadow of `sql.Tx` (virtual-function expansion + placeholder
conforming) and otherwise behaves identically. `Transact` is the resilient path: it owns
begin -> run closure -> commit, and **retries the whole closure on lock contention / deadlock**.

### Why a closure, not a "retrying Commit" on `Tx`

A deadlocked transaction is already dead - retrying means re-running the work in a *fresh* transaction.
It is tempting to let a `Tx` record its statements and have a `CommitWithRetry()` replay them, but that is
incorrect for any transaction whose control flow depends on data it reads. Consider a transaction that
reads a counter and branches on it; between the failed attempt and the retry, another transaction may
commit a change to that counter, so the correct branch - and therefore the correct set of statements -
differs on the second attempt. Replaying the first attempt's recorded statements would apply a stale
decision. Re-running the **closure** re-reads and re-decides, so the retry stays correct. This is why
`Transact` takes `func(tx *Tx) error` rather than exposing a retrying commit on an already-begun `Tx`.

The contract that falls out of this: the closure must be safe to run more than once. Its database work is
transactional (a failed attempt rolls back), but any *non-transactional* side effect it performs -
in-memory mutation, channel send, counter bump - may run on each attempt.

### Retry bound and jitter

`transactMaxAttempts` is a constant (8). Lock-contention retry exists to ride out *transient* deadlocks,
which clear in one or two attempts; if eight jittered retries do not clear it, the contention is
structural and more retries only delay surfacing the real problem while piling up latency. So there is no
workload where a larger bound is meaningfully better, and a per-call or per-`DB` knob would be surface
area nobody tunes (it can be added later if a real deployment ever proves the need - easy to add, hard to
remove). The backoff is jittered so that several callers losing the same deadlock do not retry in
lockstep and re-collide.

### `XACT_ABORT ON` for SQL Server

`Transact` issues `SET XACT_ABORT ON` for the mssql driver at the start of each attempt. Without it, SQL
Server leaves some statement errors non-fatal to the transaction, so a doomed transaction can limp along
and the *eventual* failure surfaces as an opaque "COMMIT TRANSACTION request has no corresponding BEGIN
TRANSACTION" - masking the original error (e.g. a deadlock) and defeating retry classification. With
`XACT_ABORT ON`, any statement error aborts the whole transaction server-side, so the real error is the
one that surfaces.

### A cancelled SQL Server transaction reaches the driver as a network error (`mssqlTxContext`)

go-mssqldb v1.11.2 rolls a transaction back on the context it began with (`Conn.transactionCtx`). When that context
is **cancelled**, the rollback request is sent and the call returns at once with the server's reply unread
(`noAttn`), while `checkBadConn` leaves the connection valid, so `database/sql` - which keeps a connection after a
rollback when the driver implements `SessionResetter` and `Validator` - pools it. The next request on it goes out
before the old reply is read, the server closes the socket, and that unrelated caller fails with `Read: EOF`
([microsoft/go-mssqldb#390](https://github.com/microsoft/go-mssqldb/issues/390), from #293; the fix,
[#486](https://github.com/microsoft/go-mssqldb/pull/486), is unmerged). A **deadline** is safe, because
`DeadlineExceeded` is a `net.Error` and the driver marks a connection bad on one. The deprecated
`denisenkom/go-mssqldb` had no such bug: its rollback sent an attention and read until the server confirmed it -
without a limit, which is the hang that moved sequel to the maintained driver in v1.17.1.

So `beginTx` begins every SQL Server transaction, under `Transact` or `BeginTx`, on `mssqlTxContext`, whose `Err`
wraps a cancellation as `connCanceledError`: a `net.Error` whose message and `errors.Is` are the cancellation's.
The driver marks the connection bad, as after a deadline, and `database/sql` discards it; the cost is one reconnect
per cancelled transaction. A cancelled `BEGIN` or `COMMIT` now discards its connection too, where the driver's
attention used to keep it. Remove `mssqlTxContext` and `plainCancellation` once a driver release fixes the rollback.

**The wrapper must not reach callers.** A caller testing `errors.As(err, &net.Error)` before checking for a
cancellation would take it for a lost connection. `database/sql` and the driver return the context's `Err` as is from
`BEGIN` (including the pool wait before it), `COMMIT` and `ROLLBACK`, so `plainCancellation` unwraps it inside the
instrumented call in `beginTx` and `Tx.finalize`, and telemetry sees the plain cancellation too.
`TestTransact_CancellationIsNotANetworkError` (fixtures) failed on all three without it. `sql.Tx`'s own context
usually carries the plain cancellation, since `WithCancel` attaches to the parent's `cancelCtx` through the embedded
`Done` and `Value`. Two cases leak the wrapper there, and sequel cannot unwrap them, because database/sql reports
them from inside `sql.Tx` (`Commit`'s early return, `Rows.Err`). One is a parent that is not backed by a `cancelCtx`.
The other is a parent cancelled after the driver's `BEGIN` returns but before `beginDC` derives the child, which
copies the parent's `Err`. Both still read `context canceled` and match `errors.Is(err, context.Canceled)`.

Rejected:

- **Reporting the cancellation as `DeadlineExceeded`.** The driver would discard the connection just the same, but
  callers would see a deadline where they cancelled, and `Canceled` versus `DeadlineExceeded` is how many tell a
  client that left from a slow query.
- **Holding a `sql.Conn` and discarding it with `Raw` returning `driver.ErrBadConn`.** `Conn.grabConn` checks
  `done` before taking `closemu`, so a `Raw` racing `database/sql`'s own rollback - which closes the `Conn` when the
  driver reports the connection bad - dereferences a nil driver connection. Nothing public waits for that rollback.
  It also needed a `BEGIN` retry of its own (`Conn.BeginTx` does not retry `driver.ErrBadConn`, which go-mssqldb
  reports for a connection the server closed while pooled) and an `AfterFunc` for a `BeginTx` abandoned after its
  context ended.

**What is left is the driver's.** `Conn.Close` returns the connection's read buffer to a `sync.Pool` before it
closes the socket, so discarding a connection whose rollback returned early races the rollback's response reader
against the next connection to take the buffer. A reply arriving in that window is written into another connection's
buffer: rare, but a real hazard, not only a race-detector report. The race detector reports it after a deadline on an
unmodified sequel, and routing cancellations to the same path makes it more frequent. It replaces #390's own race,
the reader against the next checkout of the pooled connection. `TestTransact_EndedContextLeavesThePoolUsable`
(fixtures) therefore skips SQL Server under `-race`, and CI's SQL Server job runs it again without the race detector.
It runs 20 iterations per case on a one-connection pool; without the workaround, 19-20 of 20 statements after a
cancelled transaction failed, except under `cancelled/in_flight/Transact`, which fails about once in 300 and is left
to the other cases, since they exercise the same workaround. It once ran 300 iterations on SQL Server, which took CI
161s - most of it the deadline cases waiting out their deadlines - and caught nothing 20 do not.

### SQL Server keeps a transaction's isolation level on the session

A level passed to `BeginTx` on SQL Server is still set on the connection after the transaction ends, so the pool hands
it to the next caller, and `Transact` runs at it too: go-mssqldb begins a default-level transaction at whatever level
the session holds. The server keeps the level as session state, and the reset a reused connection gets clears
`XACT_ABORT` but not the level - probed on SQL Server 2019 with go-mssqldb at TDS 7.4, although older Microsoft posts
say 2014 began resetting it for TDS 7.3 clients. A plain `SET TRANSACTION ISOLATION LEVEL` leaks the same way. The pgx
and MySQL drivers scope the level to the transaction (MySQL's `SET TRANSACTION`, without `SESSION`, covers only the
next one).

Sequel documents it on `BeginTx` rather than fixing it. go-mssqldb's `Connector.SessionInitSQL` runs on every reset
and could restore READ COMMITTED, but at a round trip every time any statement takes a pooled connection. Restoring it
after each transaction needs the connection held past the transaction's end, where a statement must not race
`database/sql`'s rollback of a cancelled transaction (the `grabConn` race above). So a `Transact` that takes options,
if one is ever added, should accept only the default and READ COMMITTED on SQL Server. To test that a level took
effect, check behaviour - whether a second read sees another session's commit - not a variable: inside a transaction
begun at READ COMMITTED, MySQL's `@@transaction_isolation` and MariaDB's `@@tx_isolation` still read REPEATABLE-READ.

## Statement batches (`Tx.Batch`, `batch.go`, `batchresults.go`)

The contract is on the `Batch`, `BatchResults` and `Tx.Batch` godoc; this is why it has the shape it does.

### A batch, not a pipelined transaction

A pipeline sends statements before reading any result, so no statement in it can take an earlier one's result
as an argument, and no Go branch can sit between them. A "begin a pipelined transaction" API would therefore
have to forbid most of what a `Tx` closure does, or silently stop pipelining when the closure reads a result.
A `Batch` makes the boundary explicit: the caller groups the statements that are independent, and every point
where Go needs a result is a new batch. What pipelining saves is set by that dependency chain, not by the
statement count.

### Results are pulled in queue order, which is what makes one API work on every driver

`database/sql` has no pipelining, and only the pgx drivers offer it underneath, so `Send` must also work by
issuing statements one at a time - with the same results, so a caller has one code path and the SQLite suite
exercises it. The reading side decides whether that is possible. A design that delivers every result at `Send`
(handles filled in, or a per-row callback) needs each statement's rows *during* `Send` on the sequential path, so
every row-reading caller must hand over its destinations or a callback up front; reading after `Send` instead
would mean buffering `database/sql` rows, which needs its unexported `convertAssign`. A **pull reader** -
`BatchResults`, read in queue order and closed, which is pgx's own `BatchResults` shape - avoids both: on the
sequential path each statement simply runs when its result is read (`run`), from a live `*Rows` scanned by
`database/sql`; in one round trip everything was sent already and the reads walk the buffered results. The
sequential path is not a simulation of the pipelined one: each statement is a real statement there, instrumented,
charged a simulated round trip, and recorded into the transaction, because each really is one. A statement never
read still belongs to the batch, so `Close` runs it.

The price is that **the transaction belongs to the batch from `Send` to `Close`**: on the sequential path a result
set may be open, which some drivers cannot run another statement alongside (MySQL errors, others interleave), and
on either path a statement issued between reads would land at a different point relative to the batch's own
statements depending on the driver. `Tx.openBatch` is set for that window and `shortCircuit` - which every
statement method and `Send` call - refuses anything but the batch's own statements (`Tx.batchExecuting`).
`Tx.StmtContext` binds without a statement method, and binding can prepare on the connection, so it checks too and
hands back a `Stmt` whose every execution returns the refusal. `Tx.Commit` refuses while a batch is unsent or its
results are open, since committing would drop the statements not yet run. Refusing everywhere is what keeps the
same code behaving the same on every driver.

A row is only readable until the next read of the batch, which closes it. Rows the caller had not finished with -
not read to the end, not closed - are marked superseded, and a later read of them reports that and dooms the
transaction, rather than coming back empty: an empty read is what a caller takes for "nothing there", and an empty
`QueryRow` is `sql.ErrNoRows`. Rows read to the end are not superseded, so a `rows.Err()` checked after the next
read stays nil.

### There is no `DB.Batch`

PostgreSQL runs everything in a pipeline up to its sync point as **one implicit transaction**, so a batch sent
outside any explicit transaction is atomic by itself - one round trip for a whole transaction, against three for
`Transact` + `Tx.Batch` (`BEGIN`, the batch, `COMMIT`). A `DB.Batch` built on that is deliberately not offered,
because only its outcome - commits iff every statement succeeds - can be kept the same on every driver:

- In one round trip it commits at `Send`, before anything is read; on the sequential path it can only commit at
  `Close`, after the reads, holding its locks across the caller's read loop.
- In one round trip every failure is known before the first read, so it can retry on lock contention; on the
  sequential path a statement fails after earlier results were read, which a retry cannot take back.
- Results read before a later statement failed come from statements that rolled back on the sequential path, and
  fail their reads in one round trip.
- A forgotten `Close` commits in one round trip and never commits otherwise; a pipelined one holds a pool
  connection until `Close`.

It would also need a retry loop, connection handling and a transaction of its own, which is where a batch's failure
modes concentrate. `Transact` + `Tx.Batch` has the same semantics everywhere. If the round trips matter, the way to win
most of them back without a second set of semantics is for `Transact` to send its `BEGIN` together with the
transaction's first statement on pgx, which would make `Transact` + `Tx.Batch` two round trips. If the implicit
transaction is ever used again, its preconditions apply: pgx keeps it in every batch mode (the cache and describe
modes' executes share one Sync, after any cold prepare's own round trip; `exec` mode sends one `ExecBatch`;
simple-protocol mode one multi-statement query), CockroachDB only while
`enable_implicit_transaction_for_batch_statements` is on, and on PostgreSQL a statement that cannot run in a
transaction block, or an explicit `BEGIN`/`COMMIT`/`SAVEPOINT`, breaks it.

### A transaction-shaped batch would be consistent only if it were write-only

Merging the transaction into the batch - begin, queue, commit as one unit - is `DB.Batch` again, and the question
that decides it is whether the caller needs to run code between sending and committing. A caller that reads results
to decide what to do next (inserted ids, affected counts, whether to roll back, follow-up statements that depend on
them) does, and that is what `Transact` + `Tx.Batch` exists for: control has to come back to Go before the commit.

A caller that does not need it could be served consistently, but only by a **write-only** batch: statements queued,
then one `Commit` that sends them all, commits iff every statement succeeds, and returns each statement's affected
count or the first error. Every inconsistency listed above comes from reading rows while the commit point differs by
driver, and a write-only batch reads none: in one round trip it is the implicit transaction; elsewhere it is `BEGIN`,
each statement and `COMMIT`, all inside `Commit`. It commits when `Commit` returns on every driver, holds no locks
across caller code because there is none, can retry on lock contention on every driver because nothing was read
before a failure, and returns plain integers, so the scan-conversion difference does not arise. The limit is the
point: no `RETURNING`, no `SELECT` - the moment results are needed, it is `Tx.Batch`.

It is not offered because no caller has needed it yet; it is easy to add later and would leave `Tx.Batch` unchanged.
If one is added, keep it write-only - accepting a row-returning statement would bring back every difference above.

### Reaching the pgx connection, and what may run while it is borrowed

`sql.Tx` does not expose its driver connection. `Transact` therefore begins its transaction on a held `sql.Conn` on
the pgx drivers (`beginTx` with `hold` set, or the `sequel.Conn`'s own under `Conn.Transact`), and a batch reaches the `*pgx.Conn` through `Conn.Raw` while the
transaction is open. `Conn.BeginTx` and `Conn.Raw` both take the `Conn`'s read lock, and the per-call driver mutex
serializes `Raw` against the transaction's own statements. pgx's `database/sql` driver runs a transaction as a
plain server-side `BEGIN` on that same connection, so a batch sent there runs inside it. Checking out the `Conn` is
the same pool operation `BeginTx` performs, and sits inside the `BEGIN` span as `BeginTx`'s own pool wait does;
neither `DB.BeginTx` nor `Conn.BeginTx` retries a dead connection at `BEGIN`, since pgx reports it as a plain
network error rather than `driver.ErrBadConn`. **The `Conn` must be closed after the transaction ends**:
`Conn.Close` waits for an open transaction, so `transactOnce` defers the close before the rollback (defers run
last-in first-out).

Three standing constraints come from the borrow, each with the failure it prevents:

- **No caller code is invited inside `Raw`.** `Raw` holds the driver mutex every statement on the connection
  takes, so a statement issued from inside it waits forever - and so does the context-cancellation rollback, which
  needs the same mutex. So `pipeline` only *reads*: every statement's rows are copied as raw values
  (`bufferResult`, copied because pgx reuses its buffers) along with its affected count, and the caller scans them
  with `pgx.ScanRow` after `Raw` returns, using the connection's type map. Argument `driver.Valuer`s are the one
  piece of caller code that does run inside - pgx encodes arguments there - which is parity with `database/sql`,
  whose argument conversion runs under the same mutex.
- **A panic must not escape `Raw`.** `Raw`'s cleanup closes the `Conn` on a panic, and closing a `Conn` waits for
  its open transaction, which only the panicking goroutine could end - so the panic would hang instead of
  propagating. `pipeline` recovers, closes the pgx connection (it may be mid-pipeline, and a closed one is discarded
  by the pool), returns an error from `Raw`, and re-panics after. A panicking argument Valuer is what reaches it;
  `TestBatch_PanicInArgument` hangs without the recover.
- **The server's transaction state is checked before sending.** A closure that ended its transaction
  (`tx.Rollback()`) and then sent a batch would find the borrowed connection idle, and the batch would autocommit
  outside any transaction. `pipeline` returns `sql.ErrTxDone` when the connection reports `TxStatus` idle, and maps
  the `sql.ErrConnDone` of a connection `database/sql` discarded on cancellation to the same, as the sequential path
  reports both. `TestBatch_SendAfterRollback` fails without the check.

The type map is the connection's, so nothing may scan with it once the connection could be back in the pool. Rows
are scanned only while the batch is open, which is only while the transaction is; ending the transaction with the
results still open (`Tx.Rollback`, and so `transactOnce`'s deferred rollback) calls `BatchResults.abandon`, which
closes them and drops the buffered rows.

A `BeginTx` transaction does not hold a `Conn`, so its batches run statement by statement. Holding one there would
make the caller's `Commit`/`Rollback` responsible for releasing it, including on the paths where `database/sql`
finalizes the transaction itself after a cancelled context - the bookkeeping is not worth it when `Transact` is the
path that wants speed.

### Batch error recording and lifecycle

`BatchResults.fail` feeds the transaction's error slot and preserves an already-recorded error verbatim.
Pipelined failures become visible in result order, not at Send, so earlier successful results stay readable.
Once the transaction is doomed, `advance` and Close report its recorded error on either execution path.

Commit checks `unsentBatches`, `openBatch` and `batchMisuse` even outside Transact: missing Send/Close or Queue
after Send would otherwise silently discard work. Statement and scan errors fail the results in either mode;
reading past the results is a read misuse, not a statement failure. Close defers `abandon` so a panicking
argument Valuer cannot leave the transaction reserved for the batch.

Send rejects named arguments because database/sql unwraps them but pgx Batch.Queue does not. QueryRow rejects
sql.RawBytes because its backing rows close before the caller can use them.

### What differs when pipelined, and why it is documented rather than hidden

- **Pre-execution failures fail the whole batch.** In pgx's default statement-cache mode every statement not yet
  cached is prepared before any executes, and every argument is encoded before anything is sent, so a missing
  table, a syntax error or an argument it cannot encode is reported before the statements queued ahead of it have
  run, and their reads report it too; a virtual function that fails to expand is likewise caught before anything is
  sent. In `exec` and simple-protocol modes nothing is prepared first, and such a failure arrives in order. A
  failure while executing (a duplicate key) leaves the earlier statements run within the transaction, as on the
  sequential path. Either way the transaction is doomed. `TestBatch_ParseFailure` (asserting the earlier
  statement's outcome per driver) and `TestBatch_RuntimeFailure` pin the two shapes; do not "fix" the parse case
  into agreement, since that would mean giving up the pipeline.
- **Rows are scanned with pgx's conversions, not `database/sql`'s.** pgx's `database/sql` driver keeps its value
  conversion internal, so a destination is filled by pgx's scan plans. They cover the ordinary destinations but
  refuse some conversions `database/sql`'s `convertAssign` performs, and a `*any` receives pgx's native types (a
  UUID as `[16]byte`, a NUMERIC as `pgtype.Numeric`, JSON decoded). Vendoring `convertAssign` would not close the
  gap on its own, since it needs `driver.Value`s that only pgx's internal conversion produces.
- **Rows are held in memory until read**; every statement's rows are buffered, since `Send` cannot know which reads
  will ask for them. Each row is released as the reader moves past it - `Query` hands a statement's rows to its
  reader (`batchItem.rows` is cleared) and `bufferedRows.Next` drops the row it leaves - so a caller that decodes
  as it reads holds a large result raw and decoded only one row at a time. Closing a result, and closing the
  batch, drops what is left. Keep that hand-off: a second reference from the batch would hold every row until
  the batch closes, which is pinned by `TestBatch_QueryHandsRowsToReader`.
- **The first use of a statement text costs an extra round trip** on each connection, to prepare it; pgx's
  statement cache makes later uses one round trip. And any batch error invalidates pgx's cached statements for that
  batch, so the next use - the rollback that follows, or a retry - pays to deallocate and re-prepare them. Both
  are uncharged by `SimulateRTT`, and both are failure- or first-use-only costs.

### Telemetry

A pipelined batch is one round trip, so it is one operation: a `BATCH` span and duration sample, with
`db.operation.batch.size`, rather than a span per statement whose start and end would all be the same instant. The
attribute is set only when sequel started the span (`telemetry.tracing`); otherwise the span in the context is the
application's. Each batched statement still gets its Debug log line, since the span carries no text. `BATCH` is
seeded so the label is deterministic. A sequential batch is ordinary statements and is instrumented as such.
`TestBatch_Telemetry` pins both.

## `Tx` error recording and short-circuit

`Transact` sets `autoErr`: the first error is recorded in `Tx.err`, later statements return it without I/O,
and the transaction rolls back even if the closure ignores the error. This preserves the driver error needed
for retry classification instead of masking it with a cascade error, and prevents partial commits on engines
that leave a transaction usable after a statement fails. `BeginTx` does not enable recording.

All statement paths must participate, including prepared-statement executions and deferred row errors:

- `Rows` records Scan failures, streaming errors when Next or NextResultSet returns false, and Close's error. A
  healthy drain or deliberate early break records nothing of itself, but Close can still fail after a break: a driver
  discards the unread results there, and MySQL reports a later statement of a multi-statement query failing only
  then, so an ignored Close once let the closure commit. `fixtures/rows_test.go` covers ignored scan errors and
  healthy reads, `TestRows_CloseErrorIsRecorded` the Close error, with a driver whose rows fail at Close.
- `Row` records Scan/Err failures except `sql.ErrNoRows`, which is normal control flow a caller may handle and
  commit after (`TestTransact_CommitsOnErrNoRows`). An unpack failure must return a `shortErr` Row rather than
  execute an empty query: some drivers report that as `ErrNoRows`, bypassing recording
  (`TestTransact_QueryRowUnpackErrorIsNotErrNoRows`).
- **A statement whose context ended before pgx sent it reports the context's error, not `driver.ErrBadConn`**
  (`endedContext`). pgx returns `ErrBadConn` for it (`contextAlreadyDoneError` is safe to retry). `database/sql`
  retries that outside a transaction and for a `Stmt`, and its retry checks the context first, but passes it through
  from `Tx.ExecContext`, `Tx.QueryContext` and so a transaction's `Row`: `Transact` returned `driver: bad connection`
  for a cancelled request, which `IsConnectionError` took for a lost link. The mapping comes after telemetry, which
  records the driver's error, and before recording. A `Conn` maps it in `observe` instead, after marking itself lost,
  since `database/sql` closes the `sql.Conn`. `TestTransact_AStatementCancelledBeforeItIsSentReportsTheContext`
  (fixtures) cancels from a pgx query tracer.
- `Stmt` executions use the same guard and recording, whether prepared through Tx or rebound with Tx.Stmt.
  DB-prepared statements read telemetry and latency live; Tx-bound statements use the transaction's snapshots.
  Operations on `db.DB.Conn`'s raw `sql.Conn` are outside this boundary.

`Tx.mu` protects the first error and batch bookkeeping. Do not call into batch execution with it held;
Rollback snapshots the open batch under the lock and abandons it afterward. `TestTx_ConcurrentUseIsRaceFree`
protects concurrent statement use. Batch-specific refusal and result-order rules are recorded in the batch section.

## Held connections (`DB.Conn`, `conn.go`)

`DB.Conn` takes one connection from the pool and holds it, so a sequence of statements waits for the pool once. It
exists for throughput under a saturated pool, not for session state; the contract is on the `Conn` godoc.

**It shadows `sql.DB.Conn`, breaking callers that used the result as `*sql.Conn`.** A separately named method was
the compatible option, but it left `db.Conn` compiling and silently skipping placeholder conforming, virtual
functions, telemetry, `SimulateRTT` and `Transact` - a trap for every caller, not a missing feature. That is the same
reasoning that made `Query`, `QueryRow`, `Prepare` and `BeginTx` return sequel's types. The break was accepted while
the library has few users; the raw connection stays reachable as `db.DB.Conn`. **`Conn` does not embed `*sql.Conn`**,
since promoted `BeginTx`, `Raw` and `PrepareContext` would reopen the bypass. It has no `BeginTx` or `Raw` of its own
yet; add them if a caller needs them.

**`Close` returns the connection as it is.** pgx's and the MySQL driver's `ResetSession` clear nothing (pgx only
discards a connection still in a transaction), so session state outlives `Close` there; SQL Server resets the
session on the connection's next use. Discarding or resetting at `Close` would cost a reconnect or a round trip per
`Conn`, which is the cost `Conn` exists to save, so the godoc tells callers to leave no session state instead.

**A lost connection is never replaced**, because a sequence that silently continued on another connection would be
running on a different session without knowing it. `lost` makes every later call return the bare `sql.ErrConnDone`
without reaching `database/sql`. `database/sql` closes a `sql.Conn` whose driver returned `driver.ErrBadConn`, so
`observe` marks the `Conn` lost on that or on `sql.ErrConnDone`, on every path including `Row.Scan`, and returns the
bare sentinel, or the context's error when that has ended. `traceErr` is not exempted for it: every `Conn` path
returns it itself. `Transact`'s retry loop (`DB.transact`, shared with `DB.Transact`) stops when the `Conn` is lost.
`transactOnce` decides that from the transaction's own errors (BEGIN, the SET, the recorded statement error, COMMIT),
never from `fn`'s, which may carry another `Conn`'s `sql.ErrConnDone`. On pgx `tx.conn` is the `Conn`'s connection, so
batches pipeline; elsewhere it stays nil, because a batch pipelines whenever its transaction has one.

**An ended context is checked before the driver, and does not end the `Conn`.** `driver.ErrBadConn` does not always
mean the connection is gone: pgx returns it for a statement whose context is already done (pgconn's
`contextAlreadyDoneError` is safe to retry), and for any failed `Ping`. `database/sql` checks the context before a
pool checkout, so the `DB` never hands pgx such a statement, but a `sql.Conn` hands it straight through and then
closes the healthy connection. `check` therefore returns the context's error first. A context that ends between the
check and the driver still costs the `Conn`, and `observe` reports the context's error for it.

**Every call fails while the `Conn`'s own `Transact` runs** (`transacting`). `sql.Conn.BeginTx` only checks that the
`Conn` is open, so a nested `Transact` began a second transaction on a connection already in one: MySQL commits the
outer transaction at the inner `BEGIN`, and PostgreSQL's inner `COMMIT` commits the outer statements. A plain statement
on the `Conn` would run inside the transaction too, but without its error recorded, and could fire the `XACT_ABORT`
reset below mid-transaction. A nested `DB.Transact` is unaffected: it runs on another connection.
`TestConn_NestedTransactIsRefused` fails on MySQL and PostgreSQL without the guard.

**SQL Server's `XACT_ABORT ON` is a session setting**, sent as a plain batch, so it outlived `Conn.Transact` and made
the `Conn`'s later batches stop at their first error. Under `DB.Transact` the pool's `ResetSession` clears it on the
next checkout, which a held connection never gets. `xactAbortOn` records that the session has it on: the next statement
outside a transaction (`ready`) turns it off first, and the next transaction skips setting it. A sequence that ends in
a transaction, or runs several in a row, pays nothing; turning it off at the end of every transaction would cost a round
trip each. `TestConn_XactAbortEndsWithTheTransaction` reads `@@OPTIONS` and runs a batch past a failed statement.

**`Close` closes the statements prepared on the `Conn`** (`stmts`). `database/sql` does not, and a conn-bound
`sql.Stmt` closed after its connection went back to the pool closes the driver statement on a connection that may be
someone else's, serialized only by the driver connection's mutex: the MySQL driver resets the packet sequence first,
which can break another caller's open result set.

**A `Conn.Transact` whose context ends before it commits marks the `Conn` lost**, on every driver. A held connection
never passes the pool's `ResetSession`, which is what catches a pooled connection left in a transaction. And when the
context ends, `database/sql`'s `awaitDone` may win the rollback, so `transactOnce`'s deferred `Rollback` returns
`ErrTxDone` at once while the real rollback is still in flight on another goroutine. A statement issued then could
run inside the dying transaction, since nothing orders it after the rollback, and if that rollback reports
`driver.ErrBadConn`, `database/sql` closes the `sql.Conn` under it - the `grabConn` race described under the SQL Server
cancellation section. On SQL Server, `mssqlTxContext` also has the driver discard the connection. Once the `Conn` is
lost only `Close` touches it, and `sql.Conn.Close` takes `closemu` exclusively, so it waits for the rollback before the
pool validates the connection. A context that ends just after the rollback finished costs one `Conn` needlessly, which
is the cheap direction. `TestConn_EndedContextEndsTheConn` pins it on a pool of one, and
`TestConn_LostConnectionIsNotReplaced` kills the session from a second connection.

## A closed `DB` keeps its closed pool

`Close` once set the embedded `*sql.DB` to nil, so any call after it - or racing it - dereferenced nil instead of
returning `database/sql`'s closed-database error, and a reopened singleton wrote the same field while stragglers read
it. The embedded pointer is now written only before the `*DB` is handed out. The last `Close` sets `closed` and closes
the pool in place; a closed singleton leaves `singletonsMap`, and the next `OpenSingleton` makes a new `*DB`
(`OpenSingleton` loops if it looked one up just as it closed). Lock order is `db.mutex` then `singletonMutex`, and
`OpenSingleton` never holds both. `TestDB_ClosedDBFailsWithoutPanicking` and `TestDB_CloseRacesQueries` pin it.

## Error wrapping (`traceErr`)

Every error sequel returns from an operation is wrapped with `errors.Trace` at the API boundary, attaching
the stack of the failing call site. The wrapper preserves `Unwrap` and the message verbatim, so
`errors.Is`/`errors.As`, `IsLockContentionError` and retry classification all see through it.

Two exemptions, and one ordering rule, are load-bearing:

- **The `database/sql` sentinels pass through bare.** `sql.ErrNoRows` and `sql.ErrTxDone` are routine
  control flow, not failures - a stack trace on "no rows" locates nothing worth locating, and callers are
  entitled to `err == sql.ErrNoRows`, which plain `database/sql` taught them. Wrapping would silently break
  every such comparison downstream. The check in `traceErr` is *identity*, not `errors.Is`: only the bare
  sentinel is ==-comparable in the first place, so a sentinel a driver has already wrapped gains a trace
  without loss. No other error is exempt - driver errors are distinct values per occurrence, so nobody can
  compare them with `==` even against plain `database/sql`. `TestErrors_SentinelsPassThroughUnwrapped` pins
  the exemption; the fast path in `Tx.finalize` returns the sentinel directly for the same reason (and to
  stay allocation-free on the `defer tx.Rollback()` idiom).
- **Telemetry sees the raw error.** `finish(err)` runs before the wrap, so spans, metrics and the Debug log
  record what the driver reported, not the wrapper.
- Latches (`recordErr`, `Rows`/`Row` `latch`) may receive either form; they classify with `errors.Is`/
  `errors.As`, so it does not matter which.

## Errors are classified by type, never by searching their text

`IsLockContentionError`, `IsUndefinedTableError`, `IsDuplicateKeyError` and `IsConnectionError` decide by the driver's
own error in the chain. They once fell back to `strings.Contains` over `err.Error()` when there was none, and that text
can hold user data: `Transact` classifies whatever its closure returns, so an application error quoting a name that read
"database is locked" was retried, and in dwarf ran a task about 80 times in 6 seconds. No better pattern fixes that,
since user data can imitate any. Do not add a fallback back for an error that someone flattened with `%v`: the remedy
is `%w`. The pinned drivers always return their type for what the server reports, CockroachDB's retry errors included
(a `PgError` with `40001`) and SQL Server's `1205` and `1222` (an `mssql.Error`).

Two cases still read text, each narrowed to a single error's own message:

- **SQLite's missing table** has the generic code 1, so the `*sqlite.Error`'s message must start with
  `SQL logic error: no such table: `. Its start, because other messages under that code quote identifiers and bound
  arguments (`bad JSON path: '...'`). `TestErrors_SQLiteUndefinedTable` pins it.
- **Lost connections that a driver reports as plain text** (`plainConnectionErrors`) are compared whole, against errors
  that wrap no other. They are go-sql-driver/mysql's unexported `errBadConnNoWrite`, which escapes only while
  connecting, and go-mssqldb's TLS handshake cut off by the server, which it flattens with `%v`.
  `TestErrors_MySQLConnectionLostAtLogin` and `TestErrors_SQLServerConnectionLostInTLSHandshake` get them from the
  drivers, so an upgrade that rewords one fails.

go-mssqldb flattens a few more that cannot be told apart, because their text includes the socket error and its
addresses: a reset or timeout in the TLS handshake (`TLS Handshake failed: ...`), and, only with `disableretry=true` in
the DSN, a failed send (`failed to send SQL Batch: ...`, and the same for RPC, `BEGIN`, `COMMIT` and `ROLLBACK`).
Without that setting the failed send comes as a `RetryableError`, which is `driver.ErrBadConn`. They are not recognized.

`ErrLockContention` is for contention raised on purpose, such as fault injection, which once relied on the text. It
makes `Transact` retry, but it does not count in `sequel_lock_contention`, since no operation failed.

## Connection errors (`IsConnectionError`)

`IsConnectionError` answers one question for a caller deciding what a failed statement says about the statement:
did the failure come from reaching the database rather than from what was sent? Its use is to *withhold* a verdict
against the statement (a retry instead of failing it for good), so a code it misses only falls back to the
caller's own judgement, while a code it wrongly includes can keep a caller retrying a statement that can never
succeed. Every code listed is therefore about the server or the link, never about statement content.

- **The context check comes first.** `context.DeadlineExceeded` satisfies `net.Error` (it has `Timeout()` and
  `Temporary()`), so a deadline checked after the network test reads as a lost connection. A deadline or
  cancellation is the caller's own.
- **`08P01` protocol_violation is excluded from PostgreSQL's connection class.** The server raises it for a
  malformed message, which the client's own input can produce, so it is no evidence that the link failed.
- **A read-only refusal is included** (`25006`; MySQL `1290`, `1836`; SQL Server `3906`, `976`, `983`), because
  that is what writes meet on a primary demoted in a failover. The cost is a caller writing inside a transaction it
  declared read-only itself, which the godoc states.
- **Payload limits stay out even where they end the connection.** MySQL `1153` (packet too large) is not listed,
  but the server closes the connection after it, so the next statement on that connection reports
  `invalid connection`. No code list can see through that; the godoc tells callers to bound their retries.
- **SQLite returns false for every typed error.** It has no connection, and its I/O errors are about the file.
- **The real drivers' shapes are pinned** by `TestErrors_ConnectionErrorFromTheDatabase` (fixtures), which kills a
  pinned connection from a second session: PostgreSQL reports a typed `57P01`, MySQL and MariaDB the driver's
  `invalid connection` sentinel, and SQL Server a `*net.OpError` reset. A pinned `sql.Conn` is required, since
  the pool retries a dead connection on a fresh one and hides the error. The codes themselves are pinned by
  `TestErrors_IsConnectionError`.

## Duplicate keys (`IsDuplicateKeyError`)

A caller usually takes a duplicate key for "it is already there" and carries on, so a code wrongly included hides a
real failure. Only codes that mean two rows would share a key are listed; a table or constraint name that is taken is
not one.

- **SQL Server's `1750` counts only with a `1505` before it.** go-mssqldb reports a statement's last error, and
  `ADD CONSTRAINT ... UNIQUE` over duplicates ends in `1750` "could not create constraint", as does a constraint whose
  name is taken (`2714`). `mssql.Error.All` tells them apart. It is read for `1750` alone: a duplicate elsewhere in a
  batch that ended in another error does not make that error a duplicate key.
- **MySQL's `1022` ER_DUP_KEY is left out**, since MySQL 5.7 raises it for a foreign key name that is taken. A cascade
  that would duplicate a child's key has codes of its own (`1761`, `1762`).
- **SQLite needs the extended code.** The primary one, 19, is every constraint violation.
- `TestErrors_DuplicateKeyFromTheDatabase` (fixtures) pins each case against the real engines.

## Per-statement work is computed once (`querycache.go`)

Everything sequel derives from a statement depends only on its driver and text: the virtual-function expansion,
the placeholder conforming, the operation and table, the span name, and the attribute sets of its spans and metrics.
`lookupQuery` computes all of it once into an immutable `preparedQuery` and every later execution reuses it. Before,
only the expansion was cached; conforming and `parseOperation` (which upper-cased the whole statement) ran on every
call, and the span options and `attribute.NewSet` were rebuilt every time, which made sequel a large share of a
consumer's allocations. The option slices are shared and handed to OTel with `...`, so they must never be appended
to in place - `beginAt` clips before adding its timestamp.

Caching the operation label is safe even though the label set is learned at runtime: the set only grows and its cap
never resets, so a label once computed never changes. Learning still happens on first sighting - now when a
statement is first looked up rather than first executed, which `UnpackQuery` and batched statements also do.

### Lock-free hits, CLOCK eviction

The cache used to be an LRU behind one mutex, and a hit called `MoveToFront`: every statement in the process took
the same lock and wrote to the same list. The alternatives considered:

- **Copy-on-write snapshot** (the `operationLabels` pattern) suits a 128-entry set that is almost never written. Here
  a miss clones up to 4096 entries, and an application that interpolates literals into its SQL misses on nearly
  every statement.
- **Fill to a cap, then stop inserting** keeps whatever arrived first. One burst of one-off statements and the
  statements the process keeps running are uncached for the rest of its life.

So a hit is a `sync.Map` load (lock-free on Go 1.24+) plus setting the entry's `referenced` flag, checked first so
that a statement already marked is read without a write - the hit path dirties no shared cache line. A miss computes
the entry outside any lock and inserts under the mutex, where a CLOCK hand clears flags until it finds an entry not
hit since its last pass. A new entry starts unreferenced, so a statement that runs once is evicted ahead of the ones
that keep being hit, and a statement that keeps running survives any stream of one-off statements
(`TestQueryCache_HotEntrySurvivesOneOffs`). Hits set flags without the lock, so they can re-mark entries behind the
hand while it sweeps; the sweep stops after two full turns and evicts where it stands.

`RegisterVirtualFunc` clears the cache. An entry computed against the old registry and inserted after the clear would
be stale, so `clear` bumps a generation and `insert` drops an entry computed under an older one.

### `queryOp`, not a closure

`begin` returns a `queryOp` value with a `finish` method rather than a finish closure, because a returned closure is
a heap allocation per statement. `Row` holds the op inline. The same goes for `transactOp`, whose labels are built
once per driver. `Row` and `Rows` hold the `*Tx` to latch into rather than the method value `tx.recordErr`, which
allocated a closure per query.

### What is left, and what was rejected

On the global no-op tracer each statement still allocates a non-recording span and its context (`global.(*tracer)
.newSpan`). Skipping the span would mean detecting that no tracer is installed behind the global delegate, which the
OTel API does not expose. Comparing `otel.GetTracerProvider()` with the provider captured at `Open` would work, but
it would also skip spans that OTel's eBPF auto-instrumentation creates from the delegate.

Pooled buffers with unsafe `[]byte`-to-string conversion were rejected for the unpacked text. The string does not
stay inside sequel: pgx keys its prepared-statement cache by the SQL string, `db.collection.name` is a substring of it
that an OTel batch processor exports after the call returns, and an async `slog` handler can keep the Debug line.
Recycling the buffer would rewrite a pgx map key in place and could run one statement's prepared plan with another's
arguments. Caching gives the same steady-state saving with immutable strings.

## `Migrate` runs a migration only while it holds the lock

A migration runs in a goroutine while `Migrate` extends its 15-second lock every 5 seconds. Three things keep a second
runner from running it too, each the fix for a way it once did:

- **The extension does not share the caller's pool** (`chooseLeasePool`). It once ran on the same pool as the
  migration, so with `SetMaxOpenConns(1)` a long statement held the only connection, the extension waited for it, and
  the lease lapsed while the first runner was still at work; a second runner took it and both ran the migration. The
  lease pool is a second `*sql.DB` on the same DSN, capped at one connection and closed when `Migrate` returns. It is
  not opened with `Open`, so closing it releases no testing database, and it borrows the caller's telemetry.
- **The lease pool is used only once a renewal through it succeeds.** A new pool on the same DSN does not always reach
  the caller's `sequel_migrations`: a SQLite database that only its own connection can reach (in memory without
  `cache=shared`, or a temporary one) is a new, empty one from another pool, and a caller's session can point
  elsewhere (a `search_path` set on a pool of one, a MySQL `USE`). So the first file's lock is renewed through the new
  pool before the file runs, which proves the pool reaches the runner's own lock row, and through the caller's pool if
  that fails, which then keeps the lock, at the cost of the pool-of-one wait above for those callers. Up to v1.20, a
  DSN that read as private in memory kept the lock on the caller's pool instead; the test missed `file:` and a
  percent-encoded `:memory:`, and no DSN shows a session's schema, so the extensions went to a table that was not there
  and a migration past 5s failed. Reading the lock row instead of renewing it would not do: the new pool's first
  connection is the one round trip between taking the lock and running the file, and a read that stalled past the
  lease would fall back and run a file that another runner had taken meanwhile. A renewal requires the lock to still
  name the runner, so a lapsed lease is kept only if no one took it, and the lease restarts as the run does.
  `TestMigrate_ExtendsItsLockWhileHoldingEveryConnection` fails with a shared pool, and
  `TestMigrate_APrivateSQLiteDatabaseKeepsItsLockOnTheCallersPool`, `TestMigrate_KeepsItsLockInTheSessionsSchema`
  (fixtures) and `TestMigrate_DoesNotRunALockTakenBeforeTheRun` without the renewal.
- **Each extension must succeed before the lease it extends lapses.** It runs under a deadline of the last lease's
  start plus 15s, less a 2s margin, taken from before the statement that set it, so the local deadline is never later
  than the server's. Extensions are due 5s after the lease began, not 5s after the run started, and a run does not
  start on a lease already due one: it is renewed first (`renewMigrationLease`). A renewal counts only if it comes
  back before its own deadline, since on PostgreSQL `NOW()` is fixed when the statement starts: a renewal that waited
  out the lease on a row lock would write a lease that had already lapsed, which a second runner could take while this
  one ran the file. `TestMigrate_DoesNotRunOnALateRenewal` pins it. An extension that fails or misses the deadline
  cancels the run's context and waits for the goroutine before giving the lock up, unless the run's transaction has
  taken the lock over (below). Cancelling stops the statements after the one in flight; whether the in-flight one
  stops is the driver's and server's business (MySQL closes the connection, and the server may finish a DDL anyway).
  That in-flight statement is the one remaining way two runners can overlap outside a transaction; nothing short of a
  server-side lock held for the statement's lifetime prevents it.
- **The lock has an owner** (`locked_by`, a random token per `Migrate` call). Extending, releasing and completing are
  conditional on the lock still naming the runner, so a runner that lost its lock - a process paused past its lease,
  say - fails with `errMigrationLockLost` rather than recording the migration as done. MySQL counts only the rows an
  update changed, so no rows affected is confirmed by reading the lock (`migrationLockHeld`). A table made by an
  earlier version gains the column on first use (`createMigrationsTable`), tested by selecting it, since MySQL and
  SQLite have no `ADD COLUMN IF NOT EXISTS`. `TestMigrate_DoesNotCompleteALostLock` and
  `TestMigrate_AddsTheOwnerColumnToAnOldTable` pin it.

`migrationLockRenewal`, `migrationLeaseMargin` and `extendMigrationLock` are variables so that tests can make the
renewal fail or come late.

**Statements are split at a `;` that ends a line, outside strings, quoted identifiers, block comments and
dollar-quoted bodies** (`splitMigration`). Splitting the raw text on `;\n` broke a string holding a line-ending `;`
into two invalid statements after the ones before it had run. A `;` at the end of a `--` comment line still ends the
statement, because it always did and a migration may rely on it; a comment after a `;` on the same line keeps that
`;` from ending the statement. A `-- DRIVER:` directive counts only as a comment (`migrationDriverDirective`): found
anywhere in the text, one inside a string literal skipped its statement and the migration was recorded as done.
`--` comments are stripped by `stripLineComments`, which leaves one inside a quoted string alone. Whitespace inside a
statement is no longer trimmed line by line, since that rewrote multi-line string literals.

**A waiting runner backs off from 5ms to a second** (`migrationPollStart`, `migrationPollMax`), doubling with jitter.
At a flat 5ms - three statements a pass - a runner waiting out an hour-long migration sent hundreds of statements a
second for the hour. It starts at 5ms so that a short migration is still noticed at once
(`TestMigrate_AWaitingRunnerBacksOff`).

**A waiting runner takes lock contention for a held lock** (`takeMigrationLock`). On a SQLite file, a migration's
transaction (below) holds the database's write lock until it commits, so the waiter's writes fail with `SQLITE_BUSY`
once `busy_timeout` runs out, and `retryContention` gives up after eight attempts: the waiting replica's `Migrate`
failed whenever a file ran longer than that. Its statements are all safe to repeat, so it polls again instead. A
shared-cache database never gets there: modernc waits for the lock through unlock notification, bounded only by the
context. The cost is that a database locked by something stuck makes `Migrate` wait rather than fail, as a held lease
always has. `TestMigrate_AWaitingRunnerOutlastsATransaction` pins it.

The steps before the lock wait the same way: making `sequel_migrations`, and reading which migrations are complete. A
transaction that writes more than SQLite's page cache holds takes the exclusive lock then, not at its commit, so a
replica that started during a large backfill could not even read, and its `Migrate` failed after `busy_timeout`.
`TestMigrate_ARunnerStartsWhileATransactionLocksOutReaders` pins it.

**Two files with one sequence number fail `Migrate`** before anything runs (`1.a.sql` and `1.b.sql`, or `1.sql` and
`01.sql`). They were indexed by number, so one overwrote the other, ran alone, and the number was recorded as done, so
fixing the files later reran nothing. Duplicates at or below the watermark are not checked: that number is decided,
and failing a deployed application's startup over it repairs nothing.

**The caller's context bounds the call, except what keeps the lock and records the work.** `Migrate` once began from
`context.Background()` and its bookkeeping took no context, so a waiting runner polled for as long as another's
migration ran, nothing the caller passed could stop either, and its span began a trace of its own. Now every statement
and the poll take `ctx`, and `runCtx` derives from it, so a cancellation stops the statement in flight and on `pgx`,
`mssql` and `sqlite` can land on the `COMMIT`; the mark is in that transaction, so the file ends applied and marked, or
neither. A `COMMIT` that `database/sql` pre-empted by rolling back on the ended context returns `sql.ErrTxDone`, which
`runMigrationInTx` reports as the context's error. Three parts deliberately outlive `ctx`:

- **The lease is extended until the run returns** (`newMigrationRun(context.WithoutCancel(ctx))`). A cancelled
  statement can take a moment to stop; a lease that lapsed meanwhile would let a second runner start the same file
  under it.
- **The mark of a file run outside a transaction** is made once its statements have run, under a lease's length of
  its own. Its statements are done, and an unrecorded file runs again on the next `Migrate`: a one-statement
  `CREATE TABLE` then failed on "already exists" on every start. It goes through the lease pool, whose connection is
  idle once the run returns, so that its timeout is not spent waiting while the application holds every connection of
  its own pool.
- **The release runs after `ctx` ends, up to the lease's end** (`releaseMigrationLock`). Without it, every other
  runner waits out a lock that no one holds; past the lease's end the lock has lapsed anyway. Every failure after the
  lock may have been taken releases it: a failed run or mark, and a lock-taking `UPDATE` whose reply `ctx` cut off,
  which may have committed. The release is conditional on the owner, so one for a lock never taken changes nothing.

Reading the migration files is not checked against `ctx`. A `Migrate` that finds nothing left to run returns nil even
if `ctx` ended meanwhile, since the database is migrated; otherwise the next statement fails on the ended `ctx`.

A cancelled statement may still finish on the server after `Migrate` has returned and released the lock: the MySQL
driver only closes the connection, and pgx's default context handler sets a deadline on the socket and sends the
`CancelRequest` from a goroutine after the call has returned, so a statement near its end can beat it. That is the
in-flight overlap above, which the caller can now cause as well as a failed extension. SQL Server's attention and
SQLite's interrupt complete before the call returns.

Pinned by `TestMigrate_ContextEndsTheWaitForALock` (the wait), `TestMigrate_ContextStopsARunningMigration` (fixtures,
the run), `TestMigrate_ExtendsItsLockUntilAStoppedRunReturns` (the lease),
`TestMigrate_MarksAFileThatRanBeforeTheContextEnded` and `TestMigrate_MarksWhileTheApplicationHoldsThePool` (the
mark), and `TestMigrate_ARollbackBeforeTheCommitReportsTheContext` (the pre-empted `COMMIT`).

## A migration file of several statements runs in one transaction (`runMigrationInTx`)

Run a statement at a time, a file that failed midway left its earlier statements applied and ran again from its
first, so every statement had to be safe to run twice; a runner that died between the last statement and the mark
did the same. Now a file with two or more statements left after `-- DRIVER:` filtering and comment-only pieces
(`migrationStatements`) runs on `pgx`, `mssql` and `sqlite` in one transaction that also writes the mark
(`migrationInTransaction`). Anything else runs as before.

- **A statement count, not a directive.** A one-statement file is atomic by itself, so "one statement runs alone"
  is the way to run a statement that refuses a transaction (`CREATE INDEX CONCURRENTLY`, SQL Server's `ALTER
  DATABASE`, SQLite's `VACUUM`), with no syntax to learn or forget. The failure the count causes is loud: the
  engine refuses the statement inside the transaction.
- **The mark is inside the transaction**, so the commit and the mark are one event: a runner that dies before the
  commit leaves neither, and a lost lock found by the mark rolls the whole file back.
- **MySQL, MariaDB and CockroachDB are excluded.** MySQL and MariaDB commit every schema statement implicitly, so a
  transaction around the file would claim an atomicity it does not have. CockroachDB advises against schema changes
  in explicit transactions, which can fail at commit with part of them applied.
- **A plain transaction, not `Transact`'s**: a failed file returns, and the next `Migrate` runs it again. No
  `XACT_ABORT` on SQL Server: the first error stops the file and the rollback undoes it anyway, while `XACT_ABORT`
  would doom the transaction on an error the migration catches in its own `TRY/CATCH`.
- **The cost is that a file's locks last until its commit.** A schema change followed by a long backfill or index
  build in the same file keeps its table locked for the whole file, on SQLite the whole database, and locks that
  different statements take now overlap, so a deadlock with the application fails the file (the next `Migrate` runs it
  again). The README tells callers to split such files; a file must also hold no transaction control of its own.
- On PostgreSQL the mark writes `completed_on` from `clock_timestamp()`, since `NOW()` is fixed when the file's
  transaction begins. `TestMigrate_CompletedOnIsTheEnd` (fixtures) pins it.

**The transaction takes the lock over from the lease** (`migrationRun`). Once it has written the lock row, no other
runner can take the lock until it ends, and by then the file is complete or rolled back. So from then on the lease is
not extended, an extension under way is called off, and one that failed is not a lost lock. The run and the loop
extending its lease race by compare-and-swap to move it on from `running`: the run to `holding` (`takeOver`), the loop
to `abandoned` (`abandon`), and whichever loses defers. **Before the run ends, sequel cancels `runCtx` only when the
loop wins**, because all three drivers commit on the context the transaction began with (pgx's stdlib, modernc, and
go-mssqldb's `transactionCtx`): cancelled during the `COMMIT`, it can be rolled back or its outcome left unknown. The
caller's context still reaches it, since the caller asked for that. Once taken over, a run is bounded only by the
engine and the caller's context: a statement waiting for another session's lock waits as long as that lock is held,
as statements on the other engines always have.

- **PostgreSQL and SQL Server take over at the mark, which comes last.** The mark's `UPDATE` locks the row, so
  another runner's lock-taking `UPDATE` blocks until the commit and then finds the file `completed`, or until a
  rollback and then takes the lock. Writing the mark first was rejected: the transaction would hold the row for the
  whole file, and every waiting runner would block inside one statement for the duration - into a DBA's
  `statement_timeout` or `lock_timeout`, failing that replica's `Migrate`, and on SQL Server's locking read committed
  even in its `SELECT completed`. Last, the window is the commit.
- **SQLite takes over at a first write to the lock row** (`renewMigrationLock` inside the transaction). A SQLite
  write locks the whole database until the commit, so writing first costs waiters nothing they would not pay at the
  file's first write, and it makes the takeover hold from `BEGIN` rather than from whichever statement writes first.
  It also keeps WAL mode working: a deferred transaction that reads before it writes fails that write with
  `SQLITE_BUSY_SNAPSHOT`, which no retry fixes, if an extension commits in between. `BEGIN IMMEDIATE` would do the
  same, but modernc offers it only for a whole DSN (`_txlock`). The first statement holds no lock when it fails, so it
  is retried on contention. This covers a private in-memory database too, whose extension shares the caller's pool
  and would wait for the transaction's connection.
- **An extension called off on pgx still runs on the server.** pgx closes the connection, but the server finishes the
  `UPDATE` once the row unlocks; if the commit then fails, that renewal can land after the release and hold other
  runners off for one lease. Not calling extensions off on pgx and SQL Server would avoid it, at the price of a driver
  branch, for a delay that needs a failed commit to happen.
- **A one-statement SQLite file does not take over.** One that writes for longer than the lease still fails, since
  its extension cannot write. Taking that failure for a held lock would be unsafe: nothing marks the file until the
  statement ends, and a waiter can take the lapsed lease between the statement's end and the mark, and run it again.
- `TestMigrate_ATransactionHoldsItsOwnLock` pins the SQLite takeover at the first statement, and
  `TestMigrate_ATakeoverOutlastsAnExtensionUnderWay` an extension under way at the takeover, which must not cancel the
  run. `TestMigrate_ALockLostBeforeCommitLeavesNothing` (fixtures) has the file hand its own lock away, which the mark
  must find and roll back.

**The trap this leaves: a concurrent index build cannot be made safe to re-run.** That takes two statements, `DROP
INDEX CONCURRENTLY IF EXISTS` and then `CREATE INDEX CONCURRENTLY`, which this rule puts in a transaction that
PostgreSQL refuses. Splitting them across two files does not help, because the drop's file is marked done and does
not run again when the build fails. So a concurrent build stays unguarded: a failed build leaves an invalid index, and
the re-run fails on "already exists" until someone drops it - better than `CREATE INDEX CONCURRENTLY IF NOT EXISTS`,
which would skip the invalid index silently.

## Hardening against uncontrolled input

Sequel splices text into SQL, error messages, and telemetry attributes in a handful of places. The rule in
all of them is the same one `JSON_FIELD` set: **validate against a narrow charset and reject, never
escape** - per-dialect escaping rules are exactly the complexity a cross-driver library must not take on.
Four places carry input sequel does not control:

- **The leftover-database sweep** (`CreateTestingDatabase`) DROPs names read from the server's own
  catalog - anyone with CREATE DATABASE rights on a shared test server can plant a name there, and the
  name is spliced unquoted into `DROP DATABASE`. On SQL Server that splice is a batch: go-mssqldb executes
  multi-statement text, so a database named `testing_00_x; <T-SQL>` would run arbitrary SQL under the
  suite's credentials. `leftoverTestingDatabasePattern` therefore full-matches `^testing_[0-2][0-9]_[a-z0-9_]*$` -
  exactly the set of names `CreateTestingDatabase` can mint (it sanitizes to `[a-z0-9_]`) - and anything
  else is left alone. A name that fails the match is by definition not sequel's leftover, so refusing to
  drop it costs nothing. The auto-drop on `Close` (`testingDatabaseNameOf`) applies the same full match: it
  once checked only the `testing_NN_` prefix before splicing the name into its `DROP`.
- **DSN parse errors omit both the DSN and parser error text** (`dsnParseError`). Parser errors can echo
  credentials, and malformed input cannot be reliably redacted across URL, keyword, ADO and ODBC grammars.
  Report only the driver; do not wrap the original error or reintroduce a best-effort redactor.
- **A DSN's database is read and set in the driver's own grammar** (`databaseNameFromDataSourceName`,
  `setDatabaseInDataSourceName`, `serverAddress`). They once parsed with the driver to validate and then treated the
  text as a URL: an ADO DSN ending in `;` gained `?database=...`, which the driver ignores, so a testing DSN kept the
  base's own database and tests would have written to it; a PostgreSQL keyword DSN became `/testing_...`. Reading
  uses the parsed config. Setting appends the key (`;database=` on ADO and ODBC, ` dbname=''` on keyword DSNs), since
  both drivers let a later key override an earlier one, and then **re-parses and checks** the database, host, port,
  user and password, refusing a DSN it cannot rewrite - a keyword DSN ending in a backslash, which escapes the
  separator - rather than returning one that connects somewhere else. `TestDB_DatabaseInEveryDSNGrammar` pins it. SQL Server URL
  database keys must be removed case-insensitively before setting one canonical key: the driver lowercases keys and
  refuses a URL that gives one twice, so a case variant left beside it makes the testing DSN unparsable.
  Keyword testing DSNs carry `pgx+dsn://` or `cockroachdb+dsn://`; strip that prefix before driver parsing and cache
  identity calculation. This keeps keyword syntax intact while preserving the logical driver at an inferred open.
  A bare keyword DSN is inferred as pgx only when its first key is a libpq keyword and it has no `;` outside quotes
  (`isPostgresKeywordDSN`). `pgx.ParseConfig` alone is no test: it takes any unknown key for a runtime parameter, so
  every ADO SQL Server DSN parsed, and `Open("", ...)` would have sent its password to a PostgreSQL server on
  localhost. `TestDB_InferKeywordDSN` pins it.
- **`db.operation.name` is bounded, not curated** - see the section below.
- **`InsertReturnID`'s idColumn** is spliced into the statement (`RETURNING <col>` on PostgreSQL/
  CockroachDB, `OUTPUT INSERTED.<col>` on SQL Server), so it must match `identifierPattern`
  (`[A-Za-z_][A-Za-z0-9_]*`). It is validated on *every* driver, including MySQL/SQLite which never splice
  it, so a bad column name fails identically everywhere instead of only on the engines that happen to use
  it - the same portability principle as the rest of the library.

Related, and already the case: pool metrics identify a pool by parsed database name, never the raw DSN;
spans never carry statement text; the Debug log carries parameterized text only (placeholders, no argument
values); and the statement cache is bounded, with eviction (see "Per-statement work is computed once").

## Observability (`telemetry.go`)

Sequel emits OpenTelemetry traces/metrics and `slog` logs when the caller supplies providers. The design
choices below are the non-obvious ones.

**Counter instrument names carry no `_total` suffix** (`sequel_lock_contention`, `sequel_migration_runs`).
`_total` is a Prometheus naming convention, not an OpenTelemetry one: a Prometheus exporter appends it to
every counter at the scrape boundary (and de-duplicates, so a name already ending in `_total` is not
doubled), while the OTLP push path uses the instrument name verbatim. So these query in PromQL as
`sequel_lock_contention_total` / `sequel_migration_runs_total`. Do not bake `_total` into a counter's
instrument name.

### Providers via setters, not constructor options - because `Open` has nothing to instrument

`Open`/`OpenSingleton` deliberately keep the standard `database/sql` signature; telemetry is attached with
`SetTracerProvider` / `SetMeterProvider` / `SetLogger` afterward. The reflexive worry is
that operations *inside* `Open` then go uninstrumented - but `sql.Open` is **lazy**: it validates arguments
and builds the pool struct but performs **no network I/O**; the first real connection is established later,
on the first query (or `Ping`). So there is no latency, no round trip, nothing inside `Open` worth a span -
only a possible argument error, which the caller already receives as a return value. Deferring configuration
to a setter therefore loses nothing real, and keeps the two constructors drop-in compatible with
`database/sql`.

### Defaults are the global OTEL providers and a discard logger, not "off"

A freshly opened `*DB` does not start uninstrumented. `newDefaultTelemetry` seeds it with
`otel.GetTracerProvider()`, `otel.GetMeterProvider()`, and a `slog.DiscardHandler` logger. The reason is
that the overwhelmingly common deployment installs OpenTelemetry *globally* (`otel.SetTracerProvider(...)`)
and expects libraries to pick it up - requiring an explicit `db.SetTracerProvider` per pool would silently
drop sequel out of otherwise-configured traces. Defaulting to the global providers means "configured OTEL
globally" just works, and the setters remain available to override per-`DB` (or to pass `nil`, which reverts
that one signal to its default - the global provider, or the discard logger).

This is a deliberate trade against the old zero-overhead path. The global providers are **delegating
no-ops** until the application installs real ones, so an unconfigured process pays only OTEL's no-op cost
(a non-recording span from a noop tracer, `Record` calls into noop instruments) - not zero, but bounded and
constant. Because the delegating provider forwards to whatever is installed *later*, instruments and the
pool-stats callback created at `Open` time start working the moment the app calls `otel.SetMeterProvider`,
with no re-open. The practical consequence: `enabled()` is now effectively always true (every field is
non-nil), so the early-return guards exist for nil-pointer safety rather than as a live fast path. To truly
disable a signal, install an explicit no-op provider - sequel no longer treats "unset" as "off".

The telemetry is held in a single `atomic.Pointer[telemetry]` on `*DB`, seeded at `Open`/`OpenSingleton`.
Setters build a new `telemetry` value under `db.mutex` (copy-on-write via `clone`) and swap the pointer, so
reads never lock and never see a torn value. A `*Tx` captures the pointer at begin time. For an
`OpenSingleton`-shared `*DB` the pointer is process-wide for that pool - last writer wins - so callers are
told to configure once from the owning caller rather than each opener racing to set its own.

**The pool-stats callback takes no lock of sequel's.** The OTel SDK holds its own lock while it runs the callback,
and `SetMeterProvider` holds `db.mutex` while it unregisters and registers - which takes that SDK lock. A callback
that took `db.mutex` (it once did, to read `db.DB`) therefore deadlocked against a concurrent `SetMeterProvider`, and
against an `OpenSingleton` re-open. It reads `db.pool`, an atomic mirror of the `*sql.DB` set and cleared alongside it.
`TestTelemetry_SetMeterProviderDuringCollection` hangs without it. The last `Close` unregisters the callback, so a
closed pool is not kept alive by the meter, and a re-opened singleton does not stack callbacks.

A `Transact` closure that panics leaves `err` nil, so the deferred finish recovers, reports the panic as the
transaction's error - not as a commit - and re-panics.

### `db.operation.name` is learned at runtime and capped, not enumerated

The verb reported as `db.operation.name` (and used in span names) flows straight from the query's leading
token, which is attacker-influenced in any application that interpolates input into its SQL - so it cannot
be emitted verbatim without bounding it. Three designs were considered, and the shipped one is a hybrid,
because each pure form fails in a way the other fixes:

- A **static allowlist** is deterministic and attack-proof, but it must enumerate the real statement verbs of
  five dialects. An 86-entry list still missed things, and every miss reports as `OTHER` until someone
  notices. The cardinality goal never required curating a vocabulary, so the curation was pure cost.
- **Pure runtime learning** (report the first N distinct verbs seen) needs no curation, but makes the label a
  function of process *history* rather than of the query. Two consequences, both bad: an attacker who fills
  the slots first pushes the application's *own* verbs into `OTHER` - inverting the failure so that
  legitimate traffic loses its labels precisely during an incident - and the same statement can label
  differently in two processes, which is poor ground for an alert.

So: a **small seed** (`seedOperations`, ~24 verbs) reports verbatim from the first statement and can never be
crowded out, which keeps the common labels deterministic and attack-proof; everything else is **learned on
first sighting** up to `operationLabelCap` (128), which removes the curation burden for the long tail; past
the cap, `OTHER`. The learner only ever affects verbs that the static design bucketed unconditionally, so
its history-dependence is confined to cases that were strictly worse before. Verbs participating in table
extraction are seeded deliberately - `db.collection.name` and the span name should not vary with history
either.

Two details carry most of the safety:

- **Only verb-shaped tokens are learnable** (`verbPattern`, `^[A-Z][A-Z0-9_]{0,31}$`). This is what stops
  hostile input from consuming the cap at all: injected fragments, comment prefixes and arbitrary bytes are
  bucketed without occupying a slot, so filling the cap requires 128 distinct tokens that already look like
  verbs. It also bounds the length of any label sequel can emit - without it, a single 10KB token would
  become a metric attribute value and a span name.
- **The set is package-level, and copy-on-write.** Package-level because the quantity being bounded is how
  many distinct label values *this process* exports, which is not a per-pool property; the cost is that one
  pool's unusual statements consume slots shared with others, which the seed makes tolerable. Copy-on-write
  via `atomic.Pointer[map[string]bool]` plus a writer mutex - the same discipline as the virtual-function
  registry - so the hot path stays one atomic load and one map lookup, with a clone only on a genuine first
  sighting (at most 128 times per process).

Reaching the cap is reported to the operator **once**, at Info, via `logOperationCapOnce`. That is the one
fact the metrics cannot convey on their own: an `OTHER` data point does not distinguish "an odd statement"
from "labels are being dropped from here on". A malformed token is deliberately *not* a cap event - filtering
junk is normal operation, whereas exhausting the cap means the process is losing label fidelity.

Statement text is unaffected by all of this: the Debug log still carries the real query verbatim.

### Spans carry operation + table, never the statement text

`db.operation.name` is bounded as described above. `db.collection.name` (the table) is
emitted **only when `parseOperation` can determine it unambiguously** - a single target after
`FROM`/`INTO`/`UPDATE` in code, with no join, multi-table list, or subquery; keywords in strings and comments
do not count, and a table position holding a string or a comment yields no table. The alternative (best-effort table
extraction from arbitrary SQL) would produce confident-looking but wrong attributes and would inflate
span-name cardinality; omitting the table when unsure means a *present* table is trustworthy.

Spans **never** attach the statement text (`db.query.text`). Sequel is a child span under the caller's own
span, which is function-named, so operation + table + that parent identify the statement without paying
per-span text volume on every operation. The full parameterized statement is available instead in the
per-query Debug log (below), where the caller's logger level decides whether to pay for it. There was once a
`SetVerbose` switch that attached `db.query.text` to spans and force-enabled the Debug log; it was removed
because it duplicated `slog`'s own level filtering and put text on spans that the parent span already
distinguishes. Leaving text off spans keeps their volume down; it is not a redaction guarantee. Bound arguments
are not recorded directly. Literals remain in Debug query text, and driver errors recorded on spans and in Debug
logs can expose bound values, such as a duplicate key.

### Lock contention is classified once, centrally

Every query funnels through one `instrument(...)` wrapper, which is the *only* place an operation's error is
classified for the `sequel_lock_contention` counter. Classifying opportunistically wherever
`IsLockContentionError` happens to be called would be unreliable - that function may be called zero times or
several times per error. `Transact` does **not** separately increment the counter; it only reads the error
to decide whether to retry. Each failed attempt still counts exactly once - at whichever operation failed,
statement *or* commit - which is the correct semantics: N contended attempts -> N increments. The classification
itself goes by the driver's error code (see "Errors are classified by type"). Statements short-circuited in `Transact`
mode return before the wrapper, so they emit no span, metric, or log.

### `BEGIN`, `COMMIT` and `ROLLBACK` are instrumented operations, not free

All three originally went straight to the underlying `sql.DB`/`sql.Tx`, so they emitted no span and no
`sequel_query_duration` sample. Their latency was inside the parent `transact` span's wall time but not
broken out, so a slow commit showed up only as time in `transact` that no child span accounted for. They
share one wrapper (`instrumentTxOp`) because `database/sql` exposes all three as methods rather than SQL -
there is no statement text to unpack, and the operation keyword is looked up as the statement.

The sharper problem was the **contention counter**. A serialization failure very often surfaces at `COMMIT`
rather than at a statement - that is the normal shape on CockroachDB and on PostgreSQL under `SERIALIZABLE`,
where conflicts are detected at commit time. `Transact` retried those correctly (it reads the commit error),
but nothing incremented `sequel_lock_contention`, because no *instrumented* operation had failed. The
counter therefore under-reported exactly the engines whose contention it was most needed for. Routing commit
through the same `instrument` wrapper as every statement closes that hole, and is why the wrapper - not a
bespoke span - is the right home for it.

Two details make the instrumentation honest:

- **The span needs a parent, and `sql.Tx.Commit` takes no context.** `BEGIN` has the caller's context
  passed to `BeginTx`, but a commit span hung off `context.Background()` would orphan at the root of a
  trace, which is worse than no span. So `Tx` stores the context the transaction began with (`tx.ctx`)
  purely to scope the end spans; `sql.Tx` stores its own context for the same reason. In `Transact` that
  context carries the `transact` span, so all three nest alongside the statements between them. The
  exception is a transaction from `DB.Begin()`, which has no context to offer and therefore does orphan -
  consistent with `Tx.Exec`/`Tx.Query`, whose non-context variants already do, and unavoidable without
  changing an API that deliberately mirrors `database/sql`. `Begin` is defined as
  `BeginTx(context.Background(), nil)` - exactly as `sql.DB.Begin` is - so there is one instrumented path
  rather than two.
- **`ErrTxDone` is not an operation, and must be reported as nothing.** `sql.Tx` answers a call on an
  already-finalized transaction with `ErrTxDone` *without a round trip*. Reporting that would stamp an error
  span and a `status=error` duration sample for a database error that never happened. That is not a corner
  case: a `Transact` whose context is cancelled reaches its deferred rollback *after* `database/sql`'s own
  `awaitDone` goroutine has finalized the transaction, so every cancelled request - an ordinary client
  disconnect - would manufacture a failed `ROLLBACK`. `instrumentTxEnd` therefore decides instrumentation
  **after** running the call and emits nothing when the answer is `ErrTxDone`. This is why `telemetry.begin`
  was split to expose `beginAt`: the span still has to be back-dated to the true start, so its duration
  covers the whole operation rather than only the part after the decision.

### `Tx.done` is an optimization, and only `nil` may set it

`Tx.done` exists to skip the round trip, the span, and the simulated delay for `defer tx.Rollback()` next to
a successful `Commit` - the most common transaction idiom in Go. Two properties are load-bearing, and both
were gotten wrong in a first cut:

- **Only a `nil` error sets it.** The tempting rule - mark the transaction finalized whenever a call
  completes - is wrong, because `sql.Tx.Commit` opens with a context precheck that returns `ctx.Err()`
  **without** finalizing (`// Check context first to avoid transaction leak`). A `Tx` that recorded itself as
  done there would answer a subsequent `Rollback` with `ErrTxDone` where `database/sql` would have issued a
  real `ROLLBACK` - the caller believes it released locks it still holds, which is far worse than a redundant
  round trip. A `nil` return is the one outcome that *proves* finalization, and being conservative costs at
  most one extra call that returns `ErrTxDone`, which is free (no round trip, and no telemetry).
- **It is `atomic.Bool`, not `bool`.** `sql.Tx` finalizes with a compare-and-swap on an `atomic.Bool`
  precisely so that concurrent `Commit`/`Rollback` - a watchdog goroutine rolling back on timeout while the
  main path commits - is safe. A plain `bool` in the shadow reintroduces a data race in front of a type that
  does not have one, turning a downstream consumer's `-race` suite red.

The flag is not the correctness boundary; `sql.Tx`'s own CAS is. Two goroutines may both find `done` false
and both call through - exactly one wins, and the loser's `ErrTxDone` is reported as nothing.

### `QueryRow` returns `*sequel.Row` to capture the deferred error

`database/sql` defers a `QueryRow` error to `Scan`, so timing the call alone cannot observe success/failure.
`QueryRow`/`QueryRowContext` therefore return a `*sequel.Row` that embeds `*sql.Row` and overrides `Scan`
(and `Err`) to end the span, record duration, and classify contention at the moment the error becomes
available. This is the same shadowing technique already used for `sql.Tx` and the `DB` query methods, so it
introduces no new pattern. Embedding keeps `QueryRow(...).Scan(...)` source-compatible; only code that
explicitly stores the result as `*sql.Row` must change. The trade-off, documented on the type: duration is
measured until `Scan`, and a `Row` whose `Scan`/`Err` is never called leaves its span unended - the same
resource-leak shape as an unscanned `sql.Row`.

### Operation errors are not logged above Debug

Callers own error logging, so sequel emits no Warn/Error log for a failed operation. Debug query lines include
statement and error text; gate them with `logger.Enabled` before building attributes. Migrate logs attempts at
Info regardless of outcome. Traces record error messages and metrics record error status independently of the
logger's level.

## Simulated network latency (`DB.SimulateRTT`, `rtt.go`)

The contract is on the `SimulateRTT` godoc; this is why it has the shape it does. It exists because the
test suite is the one place where the network is *free*: against in-memory SQLite or a server on localhost
a round trip costs microseconds, so a loop that issues one query per element performs indistinguishably
from one that batches, and the timeout and cancellation paths never fire.

### Charged per round trip, not per call

The delay is charged per *round trip*, which is what makes the number a test reads meaningful: a
`Transact` over three statements pays it five times, because `BEGIN` and `COMMIT` are round trips too, and
that is exactly the cost a chatty transaction imposes on a real deployment. This is why `Begin`/`BeginTx`,
`Commit` and `Rollback` are charged at all - `Commit`/`Rollback` had no shadow before this and gained one
(which then became the seam for instrumenting the whole transaction lifecycle - see "`BEGIN`, `COMMIT` and
`ROLLBACK` are instrumented operations"), and `transactOnce` was switched from
`sqlTx.Commit()`/`sqlTx.Rollback()` to the `Tx` wrappers so its own commit and rollback are charged like a
caller's. `InsertReturnID` is one statement on
every driver and correctly pays once, since it delegates to `ExecContext`/`QueryRowContext` rather than
issuing anything itself. On SQL Server the count is one higher, because the `SET XACT_ABORT ON` preamble
`transactOnce` issues is a round trip like any other; it is charged explicitly there, since it goes out on
the raw `sql.Tx` and so bypasses the instrumented path.

A `Batch` is charged by what it really costs on the wire: a pipelined `Send` pays the delay once, and a
sequential one pays it per statement, because it issues them through the `Tx` methods. That difference is the
point of the feature, and `TestBatch_OneRoundTripOnPostgres` uses the simulation to assert it. (The prepare round
trip pgx makes the first time a statement text is used on a connection is not charged; the test warms the
statements first.)

Executions of a prepared `Stmt` are charged like any statement - each execution is a round trip, and since
the `Stmt` shadow exists for the no-partial-commit net, sequel is in the path anyway (a Tx-bound `Stmt`
uses the transaction's captured delay; a DB-bound one reads the pool's current value, like `DB` methods).

Three things are deliberately *not* charged. The boundary is not simply "what sequel shadows" - `Close` is
shadowed and exempt - but "caller-facing work sequel is in the path of":

- **Raw handles.** The `*sql.Conn` from `db.DB.Conn` talks to the driver directly; sequel is not in the path.
  A `sequel.Conn` is, and is charged like the `DB`.
- **Fetching successive rows from an open `Rows`.** Drivers batch that transfer, so charging a full round
  trip per `Next()` would model the wire *worse* than charging nothing - it would make a 1000-row scan look
  like 1000 round trips when the driver made a handful.
- **Lifecycle**: `Close` on a pool or a `Stmt`, and the `DROP` that retires a testing database. Neither is
  work a caller waits on in the code under test, and the drop already runs under a 5s budget that injected
  latency would eat into.

`Ping`/`PingContext` are the odd pair: they gained a shadow for the delay even though - unlike every other
shadowed method - they are *not* instrumented. A ping is unambiguously a round trip, so leaving it free
would make the contract false; but sequel has never traced a ping, and injecting latency is not a reason to
start emitting spans for it.

### The pause sits inside the span, and honors the context

`instrumentExec` pauses *after* `t.begin`, so an operation's recorded duration includes the simulated
latency. That is the point of simulating it - the numbers a test reads, in traces as well as at the call
site, should be the ones a caller would experience. Unpacking the query is local string work, not a round
trip, so it stays outside the pause.

The pause is a `select` on a timer and `ctx.Done()`, not a `time.Sleep`. A context whose deadline is shorter
than the simulated latency therefore fails the operation with the context's error and never reaches the
database, which is what a real round trip that outlives its deadline does - and is what makes the feature
useful for exercising timeout handling that a localhost server never triggers. The methods without a
context (`Exec`, `Query`, `Begin`, `Commit`, `Rollback`, `Ping`) pause on `context.Background()`, so their
pause always elapses.

`instrumentQueryRow` is the one place that ignores the pause's error, and can: `database/sql` defers a
`QueryRow` error to `Scan`, and the query below the pause is issued with the same expired context, so the
driver reports the cancellation at `Scan` - where a `QueryRow` error surfaces in any case. Manufacturing a
second path to report it would only duplicate what the driver already does correctly.

### Why a setter on `*DB`, not a DSN parameter or a wrapped driver

A wrapping `driver.Driver` would catch a strictly larger set of operations (including `*sql.Stmt`), but it
has to be registered under a driver name before `sql.Open`, which pushes the decision into the DSN and out
of the caller's reach at the moment they actually want it - inside a test, on an already-open pool. The
setter matches the shape sequel already uses for telemetry: an atomic field on `*DB`, settable while the
pool is in use, snapshotted into a `Tx` at begin time so a transaction runs at one consistent latency. It
carries the same `OpenSingleton` caveat as the telemetry setters - process-wide for that pool, last writer
wins - for the same reason.

The zero value is off, and a negative duration is clamped to zero rather than wrapping into an enormous
pause. `simulateRTT` returns immediately on a zero delay, so a production pool pays one comparison per
operation.

## `modernc.org/libc` is pinned to the SQLite driver's version

`modernc.org/sqlite` is SQLite's C code translated to Go against one version of `modernc.org/libc`, and its docs require
a project to use exactly the `libc` in the driver's own `go.mod`: no other pairing is validated by its authors. Nothing
enforces it. `go get -u` raises every indirect dependency to its latest, `libc` included, the build succeeds, and the
suite can pass on one platform while another misbehaves. Sequel v1.22.0 shipped with such a mismatch.

A `go.mod` version is a minimum, and a build uses one version of a module, the highest that anything in it asks for. So
a `libc` too new here is too new in every application that imports sequel. The reverse is out of sequel's hands: an
application whose other dependencies ask for a newer `libc` gets that one, and must upgrade the SQLite driver to a
release that wants it, or force the version with a `replace` in its own `go.mod`.

After any `go get -u`, or an upgrade of the driver, set it back and tidy:

```
grep 'modernc.org/libc ' $(go list -m -f '{{.GoMod}}' modernc.org/sqlite)
go get modernc.org/libc@<that version>
go mod tidy
```

## One driver name per engine, and schemes that name it

**Every engine is its own driver name**: `mysql`, `mariadb`, `pgx`, `cockroachdb`, `mssql`, `sqlite`. There are no
families. MariaDB was once an alias that `Open` turned into `mysql`, which threw away the one fact a caller needed to
branch on it (`INSERT ... RETURNING`, regular-expression flavor, JSON storage); CockroachDB was already separate.
Families were rejected because a family name cannot target one member: if `-- DRIVER: pgx` also ran on CockroachDB, a
PostgreSQL-only statement (`CREATE EXTENSION`, `ALTER COLUMN ... TYPE ... USING`) would have no way to say so. So
`DriverName()`, `-- DRIVER:` directives and every `case` inside sequel match exact names, and a statement for both
engines lists both (`-- DRIVER: mysql mariadb`). Splitting MariaDB out broke `-- DRIVER: mysql` sections on MariaDB;
that was accepted while the library has few users, and is the release note. Two engines that share a Go driver map to
it in `physicalDriverName`; nothing else should need to know.

**A scheme names the driver, ahead of anything else in the DSN.** A bare DSN is all `SEQUEL_TESTING_DSN`,
`Open("", ...)` and `OpenSingleton("", ...)` get, and two pairs of engines share a DSN format that names neither:
pgx takes only `postgres://` and `postgresql://`, which CockroachDB uses too, and the MySQL driver's
`user:pass@tcp(host)/db` names no engine. So sequel accepts `cockroachdb://` (the scheme SQLAlchemy's CockroachDB
dialect uses), `mysql://` and `mariadb://`. Inference reads the scheme, and it is then swapped for what the driver
takes before anything parses the DSN. A `postgres://` URL is `pgx` on any port: a port that overrode a scheme once took
a MySQL DSN whose password began with `26257` for CockroachDB. Default ports remain only as the last guess for a DSN
with neither a scheme nor a recognizable format. Schemes are case-insensitive, so `lowerScheme` folds one before
anything compares it.

**`mysql://` and `mariadb://` are prefixes, not URLs.** They go in front of a DSN in the MySQL driver's own format
(`mariadb://root:pw@tcp(host:3306)/db?params`) and `trimMySQLScheme` strips them; the driver parses the rest as it
always has. An earlier version took them as URLs (`mariadb://root:pw@host:3306/db`) and converted to and from the
driver's format, which needed percent-encoding in credentials, leaked the password through `url.Parse`'s error,
could not express a `:` in a user name or a network other than `tcp`, and keyed the testing-database cache on two
spellings of one base. A prefix has none of that: it names the driver and carries nothing else. `cockroachdb://` is
the same idea in a URL format, swapped for `postgres://` (`toPostgresScheme`).

**A testing DSN must name its own driver.** It is opened without a driver name. `CreateTestingDatabase` parses a copy
of the base stripped of its pseudo-scheme, and hands the testing DSN back named for the driver asked for: a CockroachDB
one as `cockroachdb://` and a MariaDB one with the `mariadb://` prefix, whatever the base's spelling, since their
native formats cannot name them; a MySQL one with `mysql://` if the base had a pseudo-scheme, and in the driver's own
format otherwise. A named driver wins over the base's pseudo-scheme.

**The testing-database cache is keyed on the physical target**: the Go driver (`physicalDriverName`), the base stripped
of its pseudo-scheme, and the test ID. The database name carries neither the driver nor the spelling, so MySQL and
MariaDB, or PostgreSQL and CockroachDB, asked for on one server under one test ID are one database. Keyed on the
driver name or the raw text, the second caller missed the cache and dropped and recreated that database under the
first one's open handles. The cache holds the native testing DSN and each caller gets it named for its own driver. CI
runs CockroachDB on port 26300 and MariaDB through `mariadb://`, so only the schemes can identify them there.

## `CreateTestingDatabase` and the `SEQUEL_TESTING_DSN` fallback

`CreateTestingDatabase` provisions an isolated, auto-dropped database per test. When the caller names
**neither** a driver nor a base DSN, it falls back to the `SEQUEL_TESTING_DSN` environment variable (unset ->
SQLite in-memory) and infers the driver from it. This is what lets the same test suite run against every
supported server without touching test code - CI sets the variable per provider, one job each - and it is
inherited by any consumer that builds its ephemeral test databases through sequel: it gets the env-var
redirect for free, with no plumbing of its own.

The non-obvious part is *why the fallback is gated on an empty driver too*, not just an empty DSN. A caller
that passes a driver name - even with an empty DSN, which only asks for that driver's localhost default - has
expressed intent, and the env var must not override it. Sequel's own unit tests rely on this: they call
`CreateTestingDatabase("sqlite", "", ...)` and assert SQLite-specific behavior (the `db.system.name` attribute,
`sqlite_master`, file-DSN pool coalescing). Gating on the DSN alone would redirect those onto whatever server
`SEQUEL_TESTING_DSN` points at and break them. So the rule is: the fallback fills in only when the caller
expressed *no* preference at all. The integration tests under `fixtures/` pass empty/empty precisely to opt
in; the root package's white-box tests name `"sqlite"` precisely to opt out.

### The auto-drop is refcounted, and drops on the last close

`Close` drops a `testing_NN_...` database as a best-effort cleanup. The subtlety is *which* close does it.
`Open` hands out a distinct `*DB` per call - that is how a consumer gets independent pools on one shared
testing database - and every one of those handles reaches `maybeDropTestingDatabase` on its own `Close`.
Dropping per handle meant each close but the last issued a `DROP` the server could not grant while its
siblings still held connections, so it **blocked until the server gave up** - measured at 20s per attempt on
SQL Server, 5s on PostgreSQL - and then swallowed the error, leaving nothing to explain why the suite was
slow. So `testingDBRefs` counts live handles per testing database and only the last one out drops. It, the
SQLite anchors and `testingDBKeys` are keyed by `testingDatabaseKey` - the Go driver, the server's address and the
name - because one process may reach two servers under one test ID, each with a database of that name, and a
count shared between them dropped one while it was in use.

**Names are unique per process.** A testing database is `testing_HH_<token>_<base>_<test>`, where the token is six
random characters drawn once per process (`testingProcessToken`). Without it, `go test ./...` - which runs packages
as parallel processes - minted the same name for two packages' tests of the same name, and the second's
`DROP DATABASE IF EXISTS` dropped the first's database mid-run.

**Names end in a hash of the cache key**: `testing_HH_<token>_<readable>_<hash>`, where the readable part is the base
database name and test ID sanitized to `[a-z0-9_]`, cut to fit 63 characters (PostgreSQL's identifier limit; MySQL
refuses one over 64). Sanitizing is lossy - `Review/a`, `Review_a` and `review_a` all read `review_a` - so without the
hash those tests shared one database, and a second one's `DROP DATABASE IF EXISTS` could drop it under the first. A
hash of the sanitized name would collide the same way; the cache key is the identity the cache already tells apart
(Go driver, base, raw test ID), so MySQL and MariaDB, or PostgreSQL and CockroachDB, still share a database where they
should. `TestDB_TestingDatabaseNamesDoNotCollide` pins it.

Only handles that will actually attempt the drop are counted. `OpenSingleton` coalesces by DSN, so its extra
callers share one `*DB` and ride `DB.refCount`; their `Close` never reaches the drop path. Counting them
would leave the count permanently above zero and the database never dropped - hence the `retainTestingDatabase`
call sits on `OpenSingleton`'s pool-opening branch only, and on *every* `Open`.

The drop also evicts the cached DSN (`testingDBKeys` maps a database name back to its `testingDSNs` cache
key). Without that, the cache keeps handing out a DSN for a database that no longer exists - which is how a
second engine in a shared-database test failed at startup after the first had shut down. Evicting makes the
next `CreateTestingDatabase` with the same triple mint the database again, which is what asking for a testing
database after releasing every handle on the previous one should mean.

**Dropping and provisioning a name are serialized, and handles belong to a generation.** The last close used to
decide and evict under `testingGlobalMutex`, then release it for the network `DROP`. A `CreateTestingDatabase` in
that gap minted the same name again, and the pending `DROP` deleted the new database under its new handles - shown
on CockroachDB, where it also pings fine afterwards. Two mechanisms close it, and each covers a case the other cannot:

- **A per-database lifecycle lock** (`testingLifecycles`, by `testingDatabaseKey`) is held by the last close from its
  decision through the `DROP`, and by provisioning from its `DROP IF EXISTS`/`CREATE` through publishing the DSN. A
  re-provision therefore waits for a pending drop. The eviction still happens at the decision, under the global
  mutex, so a cache hit cannot hand out the DSN in the meantime. The lock is per database, so no network I/O is done
  under the global mutex. Lock order is `db.mutex`, then the lifecycle, then the global mutex; the master pool's
  handles never take a lifecycle, since its DSN names no testing database.
- **Generations** (`testingGenerations`). Each provisioning starts one, a handle records the one it was opened on
  (`DB.testingGeneration`), and reference counts and SQLite anchors are kept per generation
  (`testingGenerationKey`). A handle opened on a DSN after its database was dropped - from a cache hit taken just
  before the eviction, or a DSN kept from earlier - counts toward the dropped generation. Its last close drops and
  evicts nothing once a newer generation exists, which the lock alone could not prevent: the stale close comes after
  the new provisioning, not during it.

`testingRetireHook` holds a decided drop in place for `TestDB_ReprovisionWaitsForThePendingDrop`;
`TestDB_StaleGenerationDropsNothing` covers the stale handle.

The `DROP` runs under a 5s context timeout. The refcount means it normally runs uncontended, but a handle
that never closes - a test binary that panicked - leaves the database in use and puts the server back into
that block-until-it-gives-up state. Since the drop is best-effort either way (errors are swallowed, and
`CreateTestingDatabase` sweeps leftovers on the next run), waiting longer buys nothing. On SQL Server the timeout bounds the drop only
because the driver bounds its own wait after it: a cancelled statement sends an attention and reads until the server
confirms it, and the deprecated `denisenkom/go-mssqldb` read with no limit, so an unconfirmed attention held `Close`
until the test binary timed out. `microsoft/go-mssqldb` gives up after 5s per response and discards the connection.

### A SQLite testing database is pinned by an anchor connection

An in-memory SQLite database exists only while a connection to it is open, so "closing the last connection is
the drop" - and a pool can close every connection it holds while its handle stays open. `SetMaxIdleConns(0)`
does it outright. A pool shrink does it under concurrency: `database/sql` refuses a returned connection while
`numOpen > maxOpen` but decrements `numOpen` only later, in `finalClose`, outside the pool lock, so connections
returned together all see the old count and all close. The next statement then opens a fresh, empty database.
Measured downstream as `no such table` mid-test in ~half of a consumer's full `-race` runs, wherever a pool was
cut to two connections while several were in use.

So `retainTestingDatabase` opens one connection of its own - a separate `*sql.DB`, outside every handle's pool,
capped at one - with a SQLite testing database's first handle, and `maybeDropTestingDatabase` closes it with the
last. The database's life is then exactly the handle refcount's, which is the contract the server drivers
already keep with their `DROP`. Do not pin through a handle's own pool (an idle-connection floor, a held
`*sql.Conn`): the pool's limits are the consumer's to set, and a held connection counts against them. Pinned by
`TestDB_TestingDatabaseOutlivesItsConnections`.

A plain in-memory SQLite DSN that is not a testing database is not anchored: its lifetime is the caller's.

**A SQLite base becomes a `file:` URI with `mode=memory&cache=shared`** (`sqliteTestingBase`), whatever its shape,
replacing any other `mode` or `cache` and keeping the rest. A bare `:memory:` or `example.db` base once lost its
parameters when the testing name replaced its path, leaving a DSN that named a file and that no driver inference
recognized; a base with only one of the two settings kept it, so `mode=memory` without a shared cache gave each
connection its own empty database. `TestDB_SQLiteTestingDatabaseIsSharedMemory` pins it.

### Unit tests in the root package, integration tests under `fixtures/`

Tests that only exercise pure logic - DSN parsing, placeholder conforming, virtual-function string expansion,
lock-contention classification, telemetry plumbing - live in the root `sequel` package and never touch a
server (the telemetry tests are white-box: they read unexported `telemetry` internals, so they cannot move
and stay on SQLite). Tests that provision a real database and run SQL against it live in the test-only
`fixtures/` package, are black-box (exported API only), and are driven entirely by `SEQUEL_TESTING_DSN`. The
virtual-function tests are split deliberately across the two: the root package asserts the SQL each function
*expands to*; `fixtures/` *executes* that SQL on each engine, so a dialect expansion that is well-formed text
but invalid SQL on some server is caught. `REGEXP_TEXT_SEARCH` expands to `REGEXP_LIKE`, which exists only on
PostgreSQL 18+ and SQL Server 2025+; its fixture skips (not fails) when the engine lacks the function, so the
suite stays green on older servers while CI's modern images still exercise it.

**Testing against SQL Server 2019 locally**: its self-signed certificate has a negative serial number, which Go's
`crypto/x509` refuses to parse (`x509: negative serial number`), so the TLS handshake fails before
`TrustServerCertificate` is consulted. Run the suite with `GODEBUG=x509negativeserial=1`. CI's 2025 image does not
need it.
