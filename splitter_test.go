package main

import (
	"reflect"
	"testing"
)

func TestSplitStatements(t *testing.T) {
	cases := []struct {
		name    string
		dialect Dialect
		in      string
		want    []string
	}{
		{
			name:    "basic",
			dialect: DialectPostgres,
			in:      "CREATE TABLE a (id int);\nALTER TABLE a ADD b text;",
			want:    []string{"CREATE TABLE a (id int)", "ALTER TABLE a ADD b text"},
		},
		{
			name:    "no trailing semicolon and comment-only fragments dropped",
			dialect: DialectPostgres,
			in:      "-- header\nCREATE TABLE a (id int);\n-- trailing comment\n",
			want:    []string{"-- header\nCREATE TABLE a (id int)"},
		},
		{
			name:    "semicolons in strings and comments",
			dialect: DialectPostgres,
			in:      "COMMENT ON TABLE a IS 'x; y'; /* a; b */ SELECT 1 -- c;d\n;",
			want:    []string{"COMMENT ON TABLE a IS 'x; y'", "/* a; b */ SELECT 1 -- c;d"},
		},
		{
			name:    "postgres dollar quoting",
			dialect: DialectPostgres,
			in:      "CREATE FUNCTION f() RETURNS int AS $body$ BEGIN RETURN 1; END; $body$ LANGUAGE plpgsql;\nDO $$ BEGIN PERFORM 1; END $$;",
			want: []string{
				"CREATE FUNCTION f() RETURNS int AS $body$ BEGIN RETURN 1; END; $body$ LANGUAGE plpgsql",
				"DO $$ BEGIN PERFORM 1; END $$",
			},
		},
		{
			name:    "postgres E string with escaped quote",
			dialect: DialectPostgres,
			in:      `SELECT E'it\'s;'; SELECT 2`,
			want:    []string{`SELECT E'it\'s;'`, "SELECT 2"},
		},
		{
			name:    "postgres positional param is not a dollar quote",
			dialect: DialectPostgres,
			in:      "PREPARE p AS SELECT $1; SELECT 2;",
			want:    []string{"PREPARE p AS SELECT $1", "SELECT 2"},
		},
		{
			name:    "mysql delimiter",
			dialect: DialectMySQL,
			in:      "DELIMITER $$\nCREATE PROCEDURE p() BEGIN SELECT 1; SELECT 2; END$$\nDELIMITER ;\nSELECT `a;b` FROM t; # c;d\n",
			want:    []string{"CREATE PROCEDURE p() BEGIN SELECT 1; SELECT 2; END", "SELECT `a;b` FROM t"},
		},
		{
			name:    "sqlserver GO batches",
			dialect: DialectSQLServer,
			in:      "CREATE TABLE [a;b] (id int);\nCREATE INDEX i ON [a;b](id);\ngo\nCREATE PROCEDURE p AS BEGIN SELECT 1; END\nGO\n",
			want: []string{
				"CREATE TABLE [a;b] (id int);\nCREATE INDEX i ON [a;b](id);",
				"CREATE PROCEDURE p AS BEGIN SELECT 1; END",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SplitStatements(tc.in, tc.dialect)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestTransactionControl(t *testing.T) {
	cases := []struct {
		d    Dialect
		sql  string
		want string
	}{
		{DialectPostgres, "COMMIT", "COMMIT"},
		{DialectPostgres, "  -- note\n commit work", "COMMIT"},
		{DialectPostgres, "END", "END"},
		{DialectPostgres, "BEGIN", "BEGIN"},
		{DialectPostgres, "begin transaction isolation level serializable", "BEGIN"},
		{DialectPostgres, "START TRANSACTION", "START TRANSACTION"},
		{DialectPostgres, "ROLLBACK", "ROLLBACK"},
		{DialectPostgres, "ROLLBACK TO SAVEPOINT a", ""},
		{DialectPostgres, "SAVEPOINT a", ""},
		{DialectPostgres, "PREPARE TRANSACTION 'x'", "PREPARE TRANSACTION"},
		{DialectPostgres, "PREPARE q AS SELECT 1", ""},
		{DialectPostgres, "CREATE PROCEDURE p() LANGUAGE plpgsql AS $$ BEGIN COMMIT; END $$", ""},
		{DialectPostgres, "DO $$ BEGIN PERFORM 1; END $$", ""},
		{DialectPostgres, "COMMENT ON TABLE t IS 'COMMIT'", ""},
		{DialectPostgres, "/* COMMIT */ ALTER TABLE t ADD c int", ""},
		{DialectMySQL, "BEGIN", "BEGIN"},
		{DialectMySQL, "start transaction", "START TRANSACTION"},
		{DialectSQLServer, "ALTER TABLE t ADD c int;\nCOMMIT TRAN;", "COMMIT"},
		{DialectSQLServer, "BEGIN TRANSACTION; UPDATE t SET a=1;", "BEGIN TRANSACTION"},
		{DialectSQLServer, "IF 1=1 BEGIN SELECT 1 END", ""},
		{DialectSQLServer, "CREATE PROCEDURE p AS BEGIN BEGIN TRAN; COMMIT; END", ""},
		{DialectSQLServer, "CREATE OR ALTER PROCEDURE p AS COMMIT", ""},
		{DialectSQLServer, "SELECT [commit] FROM t", ""},
	}
	for _, c := range cases {
		if got := TransactionControl(c.sql, c.d); got != c.want {
			t.Errorf("TransactionControl(%q, %v) = %q, want %q", c.sql, c.d, got, c.want)
		}
	}
}
