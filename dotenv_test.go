package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseDotEnv(t *testing.T) {
	in := "\uFEFF# comment\n" +
		"\n" +
		"PLAIN=abc\n" +
		"export EXPORTED = value with spaces  \n" +
		"TRAILING=abc # a comment\n" +
		"HASH_IN_VALUE=pa#ss\n" +
		"DOLLAR=pa$word${NOT_EXPANDED}\n" +
		"SINGLE='lit\\n $x # not a comment' # comment\n" +
		`DOUBLE="say \"hi\"\n\\done"` + "\n" +
		"EMPTY=\n" +
		"EQUALS=a=b=c\n"
	got, err := parseDotEnv(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want := [][2]string{
		{"PLAIN", "abc"},
		{"EXPORTED", "value with spaces"},
		{"TRAILING", "abc"},
		{"HASH_IN_VALUE", "pa#ss"},
		{"DOLLAR", "pa$word${NOT_EXPANDED}"},
		{"SINGLE", `lit\n $x # not a comment`},
		{"DOUBLE", "say \"hi\"\n\\done"},
		{"EMPTY", ""},
		{"EQUALS", "a=b=c"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestParseDotEnvErrors(t *testing.T) {
	for _, in := range []string{
		"NOEQUALS\n",
		"1BAD=x\n",
		"BAD KEY=x\n",
		`K="unterminated` + "\n",
		"K='unterminated\n",
		`K="a" junk` + "\n",
		"K='it''s'\n", // no escaping inside single quotes
	} {
		if _, err := parseDotEnv(strings.NewReader(in)); err == nil {
			t.Errorf("parseDotEnv(%q): expected error", in)
		}
	}
}

func TestLoadDotEnvDoesNotOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	os.WriteFile(path, []byte("DDLR_TEST_A=from_file\nDDLR_TEST_B=from_file\n"), 0o600)
	t.Setenv("DDLR_TEST_A", "from_env")
	os.Unsetenv("DDLR_TEST_B")
	t.Cleanup(func() { os.Unsetenv("DDLR_TEST_B") })

	n, err := LoadDotEnv(path, true)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || os.Getenv("DDLR_TEST_A") != "from_env" || os.Getenv("DDLR_TEST_B") != "from_file" {
		t.Errorf("n=%d A=%q B=%q", n, os.Getenv("DDLR_TEST_A"), os.Getenv("DDLR_TEST_B"))
	}
	if n, err := LoadDotEnv(filepath.Join(dir, "missing"), false); err != nil || n != 0 {
		t.Errorf("optional missing file: n=%d err=%v", n, err)
	}
	if _, err := LoadDotEnv(filepath.Join(dir, "missing"), true); err == nil {
		t.Error("required missing file: expected error")
	}
}
