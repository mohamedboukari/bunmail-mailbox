package rfc822

import "strings"

// parseValue splits the value of a field like Content-Type into its first word,
// in lower case, and its parameters with their names in lower case. It takes
// what it can get from a broken one. Parameters that are split or encoded
// ("filename*0*") stay so, for the mail app to put together.
func parseValue(value string) (first string, params map[string]string) {
	first, rest, _ := strings.Cut(value, ";")
	for rest != "" {
		var name, param string
		end := strings.IndexAny(rest, ";=")
		if end < 0 {
			break
		}
		if rest[end] == ';' {
			rest = rest[end+1:]
			continue
		}
		name, rest = strings.ToLower(strings.TrimSpace(rest[:end])), strings.TrimLeft(rest[end+1:], " ")
		if strings.HasPrefix(rest, `"`) {
			param, rest = unquote(rest)
			_, rest, _ = strings.Cut(rest, ";")
		} else {
			param, rest, _ = strings.Cut(rest, ";")
			param = strings.TrimSpace(param)
			// Names of files often have spaces and no quotes. For the others,
			// what follows is a comment.
			if name != "filename" && name != "name" {
				param = word(param)
			}
		}
		if _, exists := params[name]; name == "" || exists {
			continue
		}
		if params == nil {
			params = map[string]string{}
		}
		params[name] = param
	}
	return strings.ToLower(word(first)), params
}

// word returns the text before the first space or comment.
func word(text string) string {
	text = strings.TrimSpace(text)
	if end := strings.IndexAny(text, " ("); end >= 0 {
		return text[:end]
	}
	return text
}

// unquote reads the quoted text at the beginning, and returns what follows it.
// Without a second quote, the text goes to the end.
func unquote(text string) (unquoted, rest string) {
	var content strings.Builder
	for i := 1; i < len(text); i++ {
		switch {
		case text[i] == '"':
			return content.String(), text[i+1:]
		// Other backslashes are there by mistake, as in C:\file.
		case text[i] == '\\' && i+1 < len(text) && (text[i+1] == '"' || text[i+1] == '\\'):
			i++
		}
		content.WriteByte(text[i])
	}
	return content.String(), ""
}

// isToken reports whether text can be a media type or an encoding.
func isToken(text string) bool {
	return text != "" && !strings.ContainsFunc(text, func(char rune) bool {
		return char <= ' ' || char > '~' || strings.ContainsRune(`()<>@,;:\"/[]?=`, char)
	})
}
