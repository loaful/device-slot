package ios

import (
	"fmt"
	"strconv"
	"strings"
)

// parseOpenStepPlist parses an Apple OpenStep ASCII property list (emitted by
// `xcrun simctl listapps`) into Go values (map[string]any, []any, string).
// Handles quoted/unquoted strings, multi-line `key =\n {`, nested dicts/arrays,
// `<hex>` data literals, and C/C++ comments without line-splitting heuristics.
func parseOpenStepPlist(src string) (any, error) {
	p := &openStepParser{s: src}
	val, err := p.parseValue()
	if err != nil {
		return nil, err
	}
	return val, nil
}

type openStepParser struct {
	s string
	i int
}

func (p *openStepParser) skipWSAndComments() {
	for p.i < len(p.s) {
		c := p.s[p.i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			p.i++
			continue
		}
		if c == '/' && p.i+1 < len(p.s) {
			if p.s[p.i+1] == '/' {
				p.i += 2
				for p.i < len(p.s) && p.s[p.i] != '\n' {
					p.i++
				}
				continue
			}
			if p.s[p.i+1] == '*' {
				p.i += 2
				for p.i+1 < len(p.s) && !(p.s[p.i] == '*' && p.s[p.i+1] == '/') {
					p.i++
				}
				if p.i+1 < len(p.s) {
					p.i += 2
				}
				continue
			}
		}
		break
	}
}

func (p *openStepParser) parseValue() (any, error) {
	p.skipWSAndComments()
	if p.i >= len(p.s) {
		return nil, fmt.Errorf("unexpected EOF in OpenStep plist")
	}
	switch p.s[p.i] {
	case '{':
		return p.parseDict()
	case '(':
		return p.parseArray()
	case '<':
		return p.parseData()
	case '"':
		return p.parseQuotedString()
	default:
		return p.parseUnquotedString()
	}
}

func (p *openStepParser) parseDict() (map[string]any, error) {
	p.i++ // consume '{'
	m := map[string]any{}
	for {
		p.skipWSAndComments()
		if p.i >= len(p.s) {
			return nil, fmt.Errorf("unterminated dict in OpenStep plist")
		}
		if p.s[p.i] == '}' {
			p.i++
			return m, nil
		}
		keyVal, err := p.parseString()
		if err != nil {
			return nil, err
		}
		p.skipWSAndComments()
		if p.i >= len(p.s) || p.s[p.i] != '=' {
			return nil, fmt.Errorf("expected '=' after key %q at %d", keyVal, p.i)
		}
		p.i++ // consume '='
		val, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		m[keyVal] = val
		p.skipWSAndComments()
		if p.i < len(p.s) && p.s[p.i] == ';' {
			p.i++
		}
	}
}

func (p *openStepParser) parseArray() ([]any, error) {
	p.i++ // consume '('
	var arr []any
	for {
		p.skipWSAndComments()
		if p.i >= len(p.s) {
			return nil, fmt.Errorf("unterminated array in OpenStep plist")
		}
		if p.s[p.i] == ')' {
			p.i++
			return arr, nil
		}
		val, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		arr = append(arr, val)
		p.skipWSAndComments()
		if p.i < len(p.s) && p.s[p.i] == ',' {
			p.i++
		}
	}
}

func (p *openStepParser) parseData() (string, error) {
	p.i++ // consume '<'
	start := p.i
	for p.i < len(p.s) && p.s[p.i] != '>' {
		p.i++
	}
	if p.i >= len(p.s) {
		return "", fmt.Errorf("unterminated data literal")
	}
	raw := p.s[start:p.i]
	p.i++ // consume '>'
	return raw, nil
}

func (p *openStepParser) parseString() (string, error) {
	p.skipWSAndComments()
	if p.i >= len(p.s) {
		return "", fmt.Errorf("unexpected EOF expecting string")
	}
	if p.s[p.i] == '"' {
		return p.parseQuotedString()
	}
	return p.parseUnquotedString()
}

func (p *openStepParser) parseQuotedString() (string, error) {
	p.i++ // consume '"'
	var b strings.Builder
	for p.i < len(p.s) {
		c := p.s[p.i]
		p.i++
		if c == '"' {
			return b.String(), nil
		}
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		if p.i >= len(p.s) {
			return "", fmt.Errorf("unterminated escape in quoted string")
		}
		esc := p.s[p.i]
		p.i++
		switch esc {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case '"', '\\', '\'':
			b.WriteByte(esc)
		case 'U', 'u':
			if p.i+4 <= len(p.s) {
				if r, err := strconv.ParseInt(p.s[p.i:p.i+4], 16, 32); err == nil {
					b.WriteRune(rune(r))
					p.i += 4
					continue
				}
			}
			b.WriteByte(esc)
		default:
			if esc >= '0' && esc <= '7' {
				end := p.i
				for end < len(p.s) && end-p.i < 2 && p.s[end] >= '0' && p.s[end] <= '7' {
					end++
				}
				oct := string(esc) + p.s[p.i:end]
				if v, err := strconv.ParseInt(oct, 8, 32); err == nil {
					b.WriteByte(byte(v))
					p.i = end
					continue
				}
			}
			b.WriteByte(esc)
		}
	}
	return "", fmt.Errorf("unterminated quoted string")
}

func (p *openStepParser) parseUnquotedString() (string, error) {
	start := p.i
	for p.i < len(p.s) {
		c := p.s[p.i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' ||
			c == '=' || c == ';' || c == ',' || c == '{' || c == '}' || c == '(' || c == ')' || c == '"' {
			break
		}
		p.i++
	}
	if p.i == start {
		return "", fmt.Errorf("unexpected character %q at %d in OpenStep plist", p.s[p.i], p.i)
	}
	return p.s[start:p.i], nil
}
