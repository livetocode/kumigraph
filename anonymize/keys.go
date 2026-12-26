package anonymize

import "strings"

// quote is a quote of a JSON text. A JSON text inside a string of another one has its quotes escaped, once more at each
// depth: 0, 1, 3, 7... backslashes. Kubernetes keeps such texts in its annotations.
type quote struct{ at, slashes int }

// nextQuote returns the first quote of v from i, or at -1.
func nextQuote(v string, i int) quote {
	j := strings.IndexByte(v[i:], '"')
	if j < 0 {
		return quote{-1, 0}
	}
	j += i
	n := 0
	for j-n > i && v[j-n-1] == '\\' {
		n++
	}
	return quote{j, n}
}

// closing returns the quote that ends the string that q starts, or at -1. The other quotes on the way are inside the
// string, so they have more backslashes; a string may also end with backslashes of its own.
func closing(v string, q quote) quote {
	for e := nextQuote(v, q.at+1); ; e = nextQuote(v, e.at+1) {
		if e.at < 0 || e.slashes%(2*q.slashes+2) == q.slashes {
			return e
		}
	}
}

// maskKeys changes the values of the keys of the rules in v, a JSON text: a string becomes a pseudonym, an object or a
// list becomes empty, a number becomes 0. Nothing else moves, neither the order nor the spaces.
func (p *Plan) maskKeys(v string) string {
	var b strings.Builder
	done := 0
	for q := nextQuote(v, 0); q.at >= 0; {
		end := q.at + 1
		for _, key := range p.keys {
			after, ok := strings.CutPrefix(v[q.at+1:], key)
			if !ok || !strings.HasPrefix(strings.TrimLeft(after, `\`), `"`) {
				continue
			}
			e := closing(v, q)
			if e.at < 0 {
				break // a text that is cut, or no JSON
			}
			from := e.at + 1
			rest := strings.TrimLeft(v[from:], " \t\r\n")
			if !strings.HasPrefix(rest, ":") {
				continue // a value, and not a key
			}
			from = len(v) - len(strings.TrimLeft(rest[1:], " \t\r\n"))
			to, text := p.value(v, from)
			if to > from {
				b.WriteString(v[done:from])
				b.WriteString(text)
				done, end = to, to
				p.unseen[key] = false
			}
			break
		}
		q = nextQuote(v, end)
	}
	b.WriteString(v[done:])
	return b.String()
}

// value returns the end of the value that starts at i, and what replaces it. A boolean and null stay.
func (p *Plan) value(v string, i int) (int, string) {
	switch q := nextQuote(v, i); {
	case i >= len(v):
	case q.at >= 0 && q.at-q.slashes == i:
		e := closing(v, q)
		if e.at < 0 { // a text that is cut: its end may hold anything
			return len(v), ""
		}
		start, end := q.at+1, e.at-q.slashes
		return e.at + 1, v[i:start] + p.pseudonym(v[start:end]) + v[end:e.at+1]
	case v[i] == '{' || v[i] == '[':
		depth := 0
		for j := i; j < len(v); j++ {
			switch v[j] {
			case '{', '[':
				depth++
			case '}', ']':
				if depth--; depth == 0 {
					return j + 1, v[i:i+1] + v[j:j+1]
				}
			case '"':
				if j = closing(v, nextQuote(v, j-min(j-i, slashesBefore(v, j)))).at; j < 0 {
					return len(v), ""
				}
			}
		}
		return len(v), ""
	case v[i] == '-' || v[i] >= '0' && v[i] <= '9': // it may be the number of somebody
		return len(v) - len(strings.TrimLeft(v[i:], "+-.0123456789eE")), "0"
	}
	return i, ""
}

func slashesBefore(v string, i int) int { return i - len(strings.TrimRight(v[:i], `\`)) }
