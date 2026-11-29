package turncredits

import (
	"regexp"
	"strings"
)

type nativeCommandAction struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

func commandEvidenceText(raw string, actions []nativeCommandAction) string {
	if raw == "" && len(actions) == 1 {
		return actions[0].Command
	}
	return raw
}

func matchesCommandDigest(digest, raw string, actions []nativeCommandAction) bool {
	if raw != "" && digest == Hash("native-command", raw) {
		return true
	}
	return len(actions) == 1 && actions[0].Command != "" && digest == Hash("native-command", actions[0].Command)
}

func localCommandItem(command string, actions []nativeCommandAction) bool {
	if len(actions) == 0 {
		return command != "" && knownLocalCommand(command)
	}
	for _, a := range actions {
		switch a.Type {
		case "read", "listFiles", "search":
		case "unknown":
			// The canonical parser returns the entire inner command for unknown.
			// If the original invocation is present, check it independently, too.
			if len(actions) != 1 || !knownLocalCommand(a.Command) || (command != "" && command != a.Command && !knownLocalCommand(command)) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// The Runtime returns the complete command when an action is unknown. Read only
// literal shell words; never expand a word, read a script file or run a parser
// in the user's process. A compound/indirect invocation has no such proof.
func literalCommandWords(text string) ([]string, bool) {
	var words []string
	for text = strings.TrimLeft(text, " \t"); text != ""; text = strings.TrimLeft(text, " \t") {
		var word strings.Builder
		for len(text) > 0 && text[0] != ' ' && text[0] != '\t' {
			c := text[0]
			text = text[1:]
			switch c {
			case '\'':
				value, rest, ok := strings.Cut(text, "'")
				if !ok {
					return nil, false
				}
				word.WriteString(value)
				text = rest
			case '"':
				for len(text) > 0 && text[0] != '"' {
					c = text[0]
					text = text[1:]
					switch c {
					case '$', 0x60:
						return nil, false
					case '\\':
						if len(text) == 0 || !strings.ContainsRune("\\\"$", rune(text[0])) {
							return nil, false
						}
						c, text = text[0], text[1:]
					}
					word.WriteByte(c)
				}
				if len(text) == 0 {
					return nil, false
				}
				text = text[1:]
			case '\\':
				if len(text) == 0 || !strings.ContainsRune("'\"\\ ", rune(text[0])) {
					return nil, false
				}
				word.WriteByte(text[0])
				text = text[1:]
			default:
				if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("_./+-", rune(c))) {
					return nil, false
				}
				word.WriteByte(c)
			}
		}
		words = append(words, word.String())
		if len(words) > 8 {
			return nil, false
		}
	}
	return words, len(words) > 0
}

var pythonHeredoc = regexp.MustCompile(`^(python3?|/usr/bin/python3)(?:[ \t]+-[ISB]+)*(?:[ \t]+-)?[ \t]*<<[ \t]*(?:'([A-Za-z_][A-Za-z0-9_]*)'|"([A-Za-z_][A-Za-z0-9_]*)")[ \t]*$`)

func knownLocalCommand(command string) bool {
	if len(command) > 8192 || strings.ContainsRune(command, 0) {
		return false
	}
	command = strings.Trim(command, " \t\n")
	words, ok := literalCommandWords(command)
	if ok && len(words) == 3 && (words[1] == "-lc" || words[1] == "-c") {
		switch words[0] {
		case "bash", "/bin/bash", "sh", "/bin/sh", "zsh", "/bin/zsh":
			command = words[2]
			words, ok = literalCommandWords(command)
		}
	}
	if !ok {
		header, body, multiline := strings.Cut(command, "\n")
		if !multiline {
			return false
		}
		match := pythonHeredoc.FindStringSubmatch(header)
		if match == nil {
			return false
		}
		delimiter := match[2] + match[3]
		lines := strings.Split(body, "\n")
		for i, line := range lines {
			if line == delimiter {
				return strings.Trim(strings.Join(lines[i+1:], "\n"), " \t\n") == "" && localPython(strings.Join(lines[:i], "\n"))
			}
		}
		return false
	}
	switch words[0] {
	case "pwd", "/bin/pwd":
		return len(words) == 1 || len(words) == 2 && (words[1] == "-L" || words[1] == "-P")
	case "python", "python3", "/usr/bin/python3":
		args := words[1:]
		for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' && strings.Trim(args[0][1:], "ISB") == "" {
			args = args[1:]
		}
		return len(args) == 2 && args[0] == "-c" && localPython(args[1])
	}
	return false
}

// Only assignments to fresh local scalar names, scalar arithmetic and printing
// those values are classified. Tokenize entire strings so delimiters inside
// quoted data cannot become commands. Imports, calls through a name,
// interpolation, attribute access and unknown syntax remain unclassified.
var pythonToken = regexp.MustCompile(`^(?:[ \t]+|\r?\n|;|'(?:[^'\\\r\n]|\\['"\\nrt])*'|"(?:[^"\\\r\n]|\\['"\\nrt])*"|[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?|[a-zA-Z][a-zA-Z0-9_]*|//|[(),=+*/%-])`)

func localPython(source string) bool {
	names := map[string]bool{"True": true, "False": true, "None": true}
	var statement []string
	haveStatement := false
	for source != "" {
		token := pythonToken.FindString(source)
		if token == "" {
			return false
		}
		source = source[len(token):]
		switch token[0] {
		case ' ', '\t':
		case '\n', '\r', ';':
			if len(statement) > 0 {
				if !localStatement(statement, names) {
					return false
				}
				haveStatement = true
				statement = statement[:0]
			}
		default:
			statement = append(statement, token)
		}
	}
	if len(statement) > 0 {
		return localStatement(statement, names)
	}
	return haveStatement
}

func localStatement(tokens []string, names map[string]bool) bool {
	if len(tokens) == 1 && tokens[0] == "pass" {
		return true
	}
	printing := len(tokens) >= 3 && tokens[0] == "print" && tokens[1] == "(" && tokens[len(tokens)-1] == ")"
	var variable string
	if printing {
		tokens = tokens[2 : len(tokens)-1]
		if len(tokens) == 0 {
			return true
		}
	} else {
		if len(tokens) < 3 || tokens[1] != "=" || tokens[0] == "print" || !asciiLetter(tokens[0][0]) {
			return false
		}
		variable, tokens = tokens[0], tokens[2:]
	}
	// An expression is a sequence of scalar operands and arithmetic operators.
	// A print argument list may also separate expressions with commas.
	for {
		if len(tokens) > 0 && (tokens[0] == "+" || tokens[0] == "-") {
			tokens = tokens[1:]
		}
		if len(tokens) == 0 {
			return false
		}
		t := tokens[0]
		if !(t[0] >= '0' && t[0] <= '9' || t[0] == '\'' || t[0] == '"' || names[t]) {
			return false
		}
		tokens = tokens[1:]
		if len(tokens) == 0 {
			break
		}
		switch tokens[0] {
		case "+", "-", "*", "/", "//", "%":
		case ",":
			if !printing {
				return false
			}
		default:
			return false
		}
		tokens = tokens[1:]
	}
	if variable != "" {
		names[variable] = true
	}
	return true
}

func asciiLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
