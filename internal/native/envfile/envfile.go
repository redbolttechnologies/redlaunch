// Package envfile edits environment files with the syntax of systemd's
// EnvironmentFile option. It does not perform any interpolation.
package envfile

import (
	"errors"
	"strings"
)

// ErrExists means the name is already used in the file.
var ErrExists = errors.New("the variable already exists")

// Variable is one assignment.
type Variable struct {
	Name  string
	Value string
}

// assignment is a variable and the bytes that define it, without the line end.
type assignment struct {
	Variable
	start, end int
}

// Parse returns the assignments systemd reads from a file, in order.
func Parse(contents string) []Variable {
	var variables []Variable
	for _, item := range parse(contents) {
		variables = append(variables, item.Variable)
	}
	return variables
}

// Set replaces a variable, or appends it when original is empty. Comments and
// all other lines stay as they are.
func Set(contents, original, name, value string) (string, error) {
	items := parse(contents)
	entry := name + "=" + quote(value)
	if name != original {
		for _, item := range items {
			if item.Name == name {
				return "", ErrExists
			}
		}
	}
	replaced := false
	if original != "" {
		// Later assignments win, so all of them have to change.
		for i := len(items) - 1; i >= 0; i-- {
			if items[i].Name == original {
				contents = contents[:items[i].start] + entry + contents[items[i].end:]
				replaced = true
			}
		}
	}
	if replaced {
		return contents, nil
	}
	if contents != "" && !strings.HasSuffix(contents, "\n") {
		contents += "\n"
	}
	return contents + entry + "\n", nil
}

// Delete removes every assignment of a variable.
func Delete(contents, name string) string {
	items := parse(contents)
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Name == name {
			contents = contents[:items[i].start] + strings.TrimPrefix(contents[items[i].end:], "\n")
		}
	}
	return contents
}

var escapes = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`")

// quote also produces a valid POSIX shell word, so the file can be sourced.
func quote(value string) string {
	return `"` + escapes.Replace(value) + `"`
}

// parse follows systemd's reader, including quotes, escapes, and continued
// lines.
func parse(contents string) []assignment {
	const (
		beforeName = iota
		inName
		beforeValue
		inValue
		valueEscape
		singleQuoted
		doubleQuoted
		doubleEscape
		comment
	)
	var items []assignment
	var name, value strings.Builder
	state, start, end, trailing := beforeName, 0, 0, 0
	finish := func() {
		text := value.String()
		if trailing > 0 {
			text = text[:len(text)-trailing]
		}
		items = append(items, assignment{Variable{strings.TrimSpace(name.String()), text}, start, end})
		name.Reset()
		value.Reset()
		state, trailing = beforeName, 0
	}
	for i := 0; i < len(contents); i++ {
		c := contents[i]
		newline, space := c == '\n' || c == '\r', c == ' ' || c == '\t'
		end = i
		switch state {
		case beforeName:
			if c == '#' || c == ';' {
				state = comment
			} else if !space && !newline {
				state, start = inName, i
				name.WriteByte(c)
			}
		case inName:
			switch {
			case newline:
				name.Reset()
				state = beforeName
			case c == '=':
				state = beforeValue
			default:
				name.WriteByte(c)
			}
		case beforeValue, inValue:
			switch {
			case newline:
				finish()
			case c == '\\':
				state, trailing = valueEscape, 0
			case state == beforeValue && c == '\'':
				state = singleQuoted
			case state == beforeValue && c == '"':
				state = doubleQuoted
			case state == beforeValue && space:
			default:
				state = inValue
				value.WriteByte(c)
				if space {
					trailing++
				} else {
					trailing = 0
				}
			}
		case valueEscape:
			state = inValue
			if !newline {
				value.WriteByte(c)
			}
		case singleQuoted:
			if c == '\'' {
				state = beforeValue
			} else {
				value.WriteByte(c)
			}
		case doubleQuoted:
			switch c {
			case '"':
				state = beforeValue
			case '\\':
				state = doubleEscape
			default:
				value.WriteByte(c)
			}
		case doubleEscape:
			state = doubleQuoted
			if strings.IndexByte("\"\\`$", c) >= 0 {
				value.WriteByte(c)
			} else if !newline {
				value.WriteByte('\\')
				value.WriteByte(c)
			}
		case comment:
			if newline {
				state = beforeName
			}
		}
	}
	if state != beforeName && state != inName && state != comment {
		end = len(contents)
		finish()
	}
	return items
}
