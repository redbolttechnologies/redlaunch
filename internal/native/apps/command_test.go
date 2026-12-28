package apps

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestParseCommand(t *testing.T) {
	for command, want := range map[string][]string{
		"  bun  run\tserver.ts ":           {"bun", "run", "server.ts"},
		`./app --name "hello world" ''`:    {"./app", "--name", "hello world", ""},
		`x 'a "b" $HOME; & \n' "c\"d\e"`:   {"x", `a "b" $HOME; & \n`, `c"d\e`},
		`x a\ b --port=$PORT "${PORT}"/ \`: {"x", "a b", "--port=20001", "20001/", `\`},
		`x "a;b" é`:                        {"x", "a;b", "é"},
		`x \$HOME`:                         {"x", "$HOME"},
	} {
		got, err := parseCommand(command, 20001)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %q, %v", command, got, err)
		}
	}
	for _, command := range []string{"", "  ", `""`, "a && b", "a | b", "a > b", "a; b", "a `id`", "$(id)", "a $HOME", "a $PORTS", `a "$SECRET"`, `a "b`, "a 'b", "a\nb", "a\x00b", "a\xffb", strings.Repeat("a", 5000)} {
		var input *InputError
		if got, err := parseCommand(command, 20001); !errors.As(err, &input) {
			t.Errorf("%.40q was accepted as %q", command, got)
		}
	}
}

func TestQuoteArguments(t *testing.T) {
	got, err := quoteArguments([]string{"/bin/x", `a"b\c`, "%n $HOME ${X}", ";", "@/bin/y"})
	if want := `"/bin/x" "a\"b\\c" "%%n $$HOME $${X}" ";" "@/bin/y"`; err != nil || got != want {
		t.Fatalf("arguments = %s, %v", got, err)
	}
	for _, arg := range []string{"a\nExecStartPost=/bin/evil", "a\rb", "\xff"} {
		if _, err := quoteArguments([]string{arg}); err == nil {
			t.Errorf("%q was accepted", arg)
		}
	}
}
