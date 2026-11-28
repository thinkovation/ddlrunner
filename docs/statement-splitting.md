# Statement splitting

Before execution, each script is split into individual statements by
`SplitStatements(script, dialect)` in `splitter.go`. The dialect comes from the
database's `driver`. The same script can therefore split differently for different
databases. Use **Preview statements** in the UI (or `POST /api/split`) to check.

The splitter is a single-pass lexer. It doesn't understand SQL grammar; it only tracks
whether it's inside a string, identifier, comment or quoted body, so it knows which
delimiters are real.

## Rules common to all dialects

| Construct | Behaviour |
|---|---|
| `'single-quoted strings'` | Opaque. `''` is an escaped quote. |
| `"double-quoted identifiers"` | Opaque. `""` is an escaped quote. |
| `-- line comments` | Kept with the statement text, but don't count as "code". |
| `/* block comments */` | Same. Not nested. |
| Comment-only / blank fragments | Dropped (e.g. a trailing comment after the last `;`). |
| Leading comments | Stay attached to the following statement. |
| Whitespace | Each statement is trimmed. |
| Final statement | Doesn't need a trailing delimiter. |

The delimiter itself is not included in the statement sent to the database.

## PostgreSQL (`driver: postgres`)

Delimiter: `;`

| Construct | Behaviour |
|---|---|
| `$$ … $$`, `$tag$ … $tag$` | Dollar-quoted bodies are opaque, so function/procedure/`DO` bodies with `;` inside stay intact. |
| `$1`, `$2` | Positional parameters, **not** dollar quotes (a tag can't start with a digit). |
| `a$b$` | `$` inside an identifier is not a dollar quote. |
| `E'it\'s'` | Backslash escapes are honoured in `E''` / `e''` strings only. |

```sql
CREATE FUNCTION customer_count() RETURNS bigint AS $$
BEGIN
  RETURN (SELECT count(*) FROM customers);   -- this ; is inside $$, not a split point
END;
$$ LANGUAGE plpgsql;
COMMENT ON TABLE customers IS 'core; do not drop';
```
→ 2 statements.

**Not supported:** SQL-standard bodies (`BEGIN ATOMIC … END`), whose inner `;`
are outside any quotes. Use a `$$` body instead.

## MySQL / MariaDB (`driver: mysql`)

Delimiter: `;`, changeable with `DELIMITER`.

| Construct | Behaviour |
|---|---|
| `` `backtick identifiers` `` | Opaque. ` `` ` is an escaped backtick. |
| `# comments` | Line comments. |
| `'…'`, `"…"` | Backslash escapes honoured (MySQL default). |
| `/*! … */` | Executable comments count as code. |
| `DELIMITER $$` | Must be on its own line. Changes the delimiter until the next `DELIMITER` line. The `DELIMITER` line itself is not sent to the server. |

```sql
DELIMITER $$
CREATE PROCEDURE p() BEGIN SELECT 1; SELECT 2; END$$
DELIMITER ;
ALTER TABLE t ADD COLUMN c int;
```
→ 2 statements.

**Caveat:** MySQL only treats `--` as a comment when followed by whitespace; the splitter
treats any `--` as a comment. This only matters for expressions like `5--3`.

## SQL Server (`driver: sqlserver`)

Delimiter: a line containing only `GO` (case-insensitive, optional trailing `;`), the
same convention as SSMS and `sqlcmd`.

| Construct | Behaviour |
|---|---|
| `;` | **Not** a split point. Statements between `GO` lines are sent as one batch. |
| `[bracketed identifiers]` | Opaque. `]]` is an escaped bracket. |
| `GO` inside a string/comment | Ignored. |

```sql
CREATE TABLE [a;b] (id int);
CREATE INDEX i ON [a;b](id);
GO
CREATE PROCEDURE p AS BEGIN SELECT 1; END
GO
```
→ 2 batches. (`CREATE PROCEDURE` must be the first statement in its batch, which is why `GO` exists.)

**Not supported:** `GO 5` (repeat count).

## Testing

`splitter_test.go` contains table-driven tests for each rule above. When changing the
splitter, add a case for the new behaviour **and** keep the existing cases passing:

```bash
go test -run TestSplitStatements -v ./...
```
