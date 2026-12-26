package logs

import (
	"strings"
)

const longest = 4000 // bytes of a query, or of a statement

// OneLine is a text on one line, without its end when it is long.
func OneLine(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > longest {
		return strings.ToValidUTF8(text[:longest], "") + "..."
	}
	return text
}

// Query is a GraphQL request on one line, without its comments and with … for its texts and its numbers: they are the
// data of the users. What tells why a query is slow stays: the sizes of the pages, true and false, and the enums, that are
// words of the schema, like the fields of order and has.
func Query(q string) string {
	var out strings.Builder
	word := ""  // the last name
	braces := 0 // open since the last parenthesis: an argument has none
	for i := 0; i < len(q); {
		if out.Len() > longest {
			break
		}
		start, c := i, q[i]
		switch {
		case strings.IndexByte(" \t\r\n", c) >= 0:
			for i < len(q) && strings.IndexByte(" \t\r\n", q[i]) >= 0 {
				i++
			}
			out.WriteByte(' ')
		case c == '#':
			for i < len(q) && q[i] != '\n' && q[i] != '\r' {
				i++
			}
		case c == '"':
			i = afterText(q, i)
			out.WriteString("…")
		case letter(c):
			for i < len(q) && (letter(q[i]) || digit(q[i])) {
				i++
			}
			word = q[start:i]
			out.WriteString(word[:min(len(word), longest)])
		case digit(c) || c == '-':
			for i++; i < len(q) && (digit(q[i]) || letter(q[i]) || strings.IndexByte(".+-", q[i]) >= 0); {
				i++
			}
			if braces == 0 && (word == "first" || word == "offset") {
				out.WriteString(q[start:i])
			} else {
				out.WriteString("…")
			}
		default:
			switch c {
			case '(':
				braces = 0
			case '{':
				braces++
			case '}':
				braces--
			}
			out.WriteByte(c)
			i++
		}
	}
	text := strings.TrimSpace(out.String())
	if len(text) > longest {
		return strings.ToValidUTF8(text[:longest], "") + "..."
	}
	return text
}

// afterText is the place after the text that begins at i. One that does not end goes to the end of q.
func afterText(q string, i int) int {
	const block = `"""`
	if strings.HasPrefix(q[i:], block) {
		for i += 3; i < len(q); i++ {
			if strings.HasPrefix(q[i:], `\`+block) {
				i += 3
			} else if strings.HasPrefix(q[i:], block) {
				return i + 3
			}
		}
		return len(q)
	}
	for i++; i < len(q); i++ {
		switch q[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return len(q)
}

func letter(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func digit(c byte) bool  { return c >= '0' && c <= '9' }
