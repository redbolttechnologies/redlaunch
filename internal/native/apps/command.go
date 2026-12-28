package apps

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxCommandLength = 4096

// parseCommand splits a start command into arguments. Quotes and backslashes
// work as in a shell, but nothing is expanded except $PORT. No shell ever sees
// the command.
func parseCommand(command string, port int) ([]string, error) {
	fail := func(format string, args ...any) ([]string, error) {
		return nil, &InputError{Message: fmt.Sprintf(format, args...)}
	}
	command = strings.TrimSpace(command)
	if command == "" {
		return fail("Enter a start command.")
	}
	if len(command) > maxCommandLength {
		return fail("The start command is too long.")
	}
	if !utf8.ValidString(command) || strings.ContainsFunc(command, func(r rune) bool { return unicode.IsControl(r) && r != '\t' }) {
		return fail("The start command must be a single line of text.")
	}
	var args []string
	var word strings.Builder
	inWord, quote := false, rune(0)
	characters := []rune(command)
	for i := 0; i < len(characters); i++ {
		c := characters[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			} else {
				word.WriteRune(c)
			}
		case c == '\\' && i+1 < len(characters) && (quote == 0 || strings.ContainsRune("\"\\$`", characters[i+1])):
			i++
			word.WriteRune(characters[i])
			inWord = true
		case c == '$':
			rest := string(characters[i+1:])
			switch {
			case strings.HasPrefix(rest, "{PORT}"):
				i += len("{PORT}")
			case strings.HasPrefix(rest, "PORT") && (len(rest) == 4 || !isNameCharacter(rest[4])):
				i += len("PORT")
			default:
				return fail("Only $PORT can be used in the start command. The application can read other variables itself. Put a literal $ in single quotes.")
			}
			word.WriteString(strconv.Itoa(port))
			inWord = true
		case quote == '"':
			if c == '"' {
				quote = 0
			} else {
				word.WriteRune(c)
			}
		case c == '\'' || c == '"':
			quote, inWord = c, true
		case c == ' ' || c == '\t':
			if inWord {
				args = append(args, word.String())
				word.Reset()
				inWord = false
			}
		case strings.ContainsRune("&|;<>`", c):
			return fail("The start command does not run in a shell, so %q has no effect. Put it in quotes if it is part of an argument.", string(c))
		default:
			word.WriteRune(c)
			inWord = true
		}
	}
	if quote != 0 {
		return fail("A quote in the start command is not closed.")
	}
	if inWord {
		args = append(args, word.String())
	}
	if args[0] == "" {
		return fail("Enter a start command.")
	}
	return args, nil
}

func isNameCharacter(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

var unitEscapes = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$")

// quoteArguments writes arguments so that systemd passes them on literally.
func quoteArguments(args []string) (string, error) {
	quoted := make([]string, len(args))
	for i, arg := range args {
		if !utf8.ValidString(arg) || strings.ContainsFunc(arg, func(r rune) bool { return unicode.IsControl(r) && r != '\t' }) {
			return "", errors.New("an argument contains a control character")
		}
		quoted[i] = `"` + unitEscapes.Replace(arg) + `"`
	}
	return strings.Join(quoted, " "), nil
}
