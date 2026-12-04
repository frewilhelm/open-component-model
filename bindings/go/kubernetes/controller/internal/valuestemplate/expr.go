package valuestemplate

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	exprStart = "${"
	exprEnd   = '}'
)

// segment is either literal text or the body of one ${...} expression.
type segment struct {
	text   string
	isExpr bool
}

// splitExpressions splits s into literal text and ${...} expressions, following kro's rules:
// braces inside an expression nest, and braces inside CEL string literals do not count. $${ is a
// literal ${, so that values copied from a chart can keep the text.
func splitExpressions(s string) ([]segment, error) {
	var segs []segment
	var text strings.Builder
	pos := 0
	for {
		start := strings.Index(s[pos:], exprStart)
		if start < 0 {
			break
		}
		start += pos
		if start > 0 && s[start-1] == '$' {
			text.WriteString(s[pos:start-1] + exprStart)
			pos = start + len(exprStart)
			continue
		}
		end, err := findExpressionEnd(s, start+len(exprStart))
		if err != nil {
			return nil, err
		}
		text.WriteString(s[pos:start])
		if text.Len() > 0 {
			segs = append(segs, segment{text: text.String()})
			text.Reset()
		}
		body := strings.TrimSpace(s[start+len(exprStart) : end])
		if body == "" {
			return nil, fmt.Errorf("empty expression at offset %d", start)
		}
		segs = append(segs, segment{text: body, isExpr: true})
		pos = end + 1
	}
	text.WriteString(s[pos:])
	if text.Len() > 0 {
		segs = append(segs, segment{text: text.String()})
	}
	return segs, nil
}

// EscapeLiteral escapes every ${ in s so that a template keeps it as text.
func EscapeLiteral(s string) string {
	return strings.ReplaceAll(s, exprStart, "$"+exprStart)
}

func joinText(segs []segment) string {
	var b strings.Builder
	for _, s := range segs {
		b.WriteString(s.text)
	}
	return b.String()
}

// findExpressionEnd returns the index of the brace that closes the expression whose body
// starts at from.
func findExpressionEnd(s string, from int) (int, error) {
	depth := 1
	var quote byte
	escaped := false
	for i := from; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == quote:
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '{':
			depth++
		case exprEnd:
			depth--
			if depth == 0 {
				return i, nil
			}
		}
	}
	return 0, fmt.Errorf("unterminated expression starting at offset %d", from-len(exprStart))
}

// toCEL turns the segments of one string into a single CEL expression. A string that is
// exactly one expression keeps the expression's type; a string mixing text and expressions
// becomes a concatenation, which only type-checks if every expression is a string.
func toCEL(segs []segment) (expr string, standalone bool) {
	if len(segs) == 1 && segs[0].isExpr {
		return segs[0].text, true
	}
	parts := make([]string, 0, len(segs))
	for _, seg := range segs {
		if seg.isExpr {
			parts = append(parts, "("+seg.text+")")
		} else {
			parts = append(parts, strconv.Quote(seg.text))
		}
	}
	return strings.Join(parts, " + "), false
}
