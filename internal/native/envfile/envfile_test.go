package envfile

import (
	"errors"
	"os/exec"
	"reflect"
	"testing"
)

func TestParse(t *testing.T) {
	contents := "# comment = ignored\n; also ignored\n" +
		"PLAIN = hello world  \n" +
		"HASH=a # not a comment\n" +
		"SINGLE='$HOME \\n'\n" +
		"DOUBLE=\"a \\\"b\\\" \\$c \\d\"\n" +
		"CONTINUED=one\\\ntwo\n" +
		"EMPTY=\nno assignment\n" +
		"LAST=$literal"
	want := []Variable{{"PLAIN", "hello world"}, {"HASH", "a # not a comment"}, {"SINGLE", `$HOME \n`},
		{"DOUBLE", `a "b" $c \d`}, {"CONTINUED", "onetwo"}, {"EMPTY", ""}, {"LAST", "$literal"}}
	if got := Parse(contents); !reflect.DeepEqual(got, want) {
		t.Fatalf("variables = %q", got)
	}
}

func TestEditingPreservesOtherLines(t *testing.T) {
	contents := "# keep\nA=1\n\nB='two\nlines'\nC=3"
	contents, err := Set(contents, "B", "RENAMED", "2")
	if err != nil {
		t.Fatal(err)
	}
	if contents, err = Set(contents, "", "D", "4"); err != nil {
		t.Fatal(err)
	}
	contents = Delete(contents, "A")
	if want := "# keep\n\nRENAMED=\"2\"\nC=3\nD=\"4\"\n"; contents != want {
		t.Fatalf("contents = %q", contents)
	}
	for _, original := range []string{"", "D"} {
		if _, err := Set(contents, original, "C", "x"); !errors.Is(err, ErrExists) {
			t.Fatalf("duplicate name: %v", err)
		}
	}
}

func TestRepeatedAssignmentsChangeTogether(t *testing.T) {
	contents, err := Set("A=1\nA=2\n", "A", "A", "3")
	if err != nil || contents != "A=\"3\"\nA=\"3\"\n" {
		t.Fatalf("contents = %q, %v", contents, err)
	}
	if got := Delete(contents, "A"); got != "" {
		t.Fatalf("after deletion = %q", got)
	}
}

// Deploy scripts source the files, so a shell has to read the same values.
func TestValuesSurviveSystemdAndShell(t *testing.T) {
	for _, value := range []string{"", " spaces ", `"`, `'`, `\`, `\n`, "$HOME ${HOME} $(id) `id`", "a#b # c", "é✓", "!x"} {
		contents, err := Set("", "", "KEY", value)
		if err != nil {
			t.Fatal(err)
		}
		if got := Parse(contents); len(got) != 1 || got[0].Value != value {
			t.Errorf("%q was read as %q", value, got)
		}
		output, err := exec.Command("sh", "-c", contents+`printf %s "$KEY"`).Output()
		if err != nil || string(output) != value {
			t.Errorf("the shell read %q as %q, %v", value, output, err)
		}
	}
}
