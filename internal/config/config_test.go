package config

import (
	"reflect"
	"testing"
)

func TestParseDotenv(t *testing.T) {
	content := "# comment\n" +
		"PLAIN=value\n" +
		"export EXPORTED=yes\n" +
		"SPACED = padded  \n" +
		"INLINE=kept # dropped\n" +
		"SINGLE='a # not a comment'\n" +
		"DOUBLE=\"line1\\nline2\"\n" +
		"MULTI=\"-----BEGIN KEY-----\nabc\n-----END KEY-----\"\n" +
		"EMPTY=\n" +
		"URL=postgres://u:p@h:5432/db?sslmode=disable\n"
	want := map[string]string{
		"PLAIN":    "value",
		"EXPORTED": "yes",
		"SPACED":   "padded",
		"INLINE":   "kept",
		"SINGLE":   "a # not a comment",
		"DOUBLE":   "line1\nline2",
		"MULTI":    "-----BEGIN KEY-----\nabc\n-----END KEY-----",
		"EMPTY":    "",
		"URL":      "postgres://u:p@h:5432/db?sslmode=disable",
	}
	if got := ParseDotenv(content); !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseDotenv =\n%q\nwant\n%q", got, want)
	}
}
