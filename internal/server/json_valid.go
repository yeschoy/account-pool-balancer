package server

import "encoding/binary"

// maxJSONValidDepth matches encoding/json's maxNestingDepth so fastJSONValid
// agrees with json.Valid on deeply nested inputs.
const maxJSONValidDepth = 10000

// fastJSONValid validates RFC 8259 JSON with semantics identical to
// encoding/json.Valid, using 8-byte SWAR inside string literals instead of a
// byte-by-byte state machine.
func fastJSONValid(b []byte) bool {
	end, ok := validJSONValue(b, skipSpace(b, 0), 0)
	if !ok {
		return false
	}
	return skipSpace(b, end) == len(b)
}

// validJSONValue validates a single JSON value starting at b[i] (which must
// already have leading whitespace skipped) and returns the byte offset right
// after the value.
func validJSONValue(b []byte, i, depth int) (int, bool) {
	if i >= len(b) {
		return 0, false
	}
	switch b[i] {
	case '"':
		return validJSONString(b, i)
	case '{':
		if depth >= maxJSONValidDepth {
			return 0, false
		}
		i = skipSpace(b, i+1)
		if i < len(b) && b[i] == '}' {
			return i + 1, true
		}
		for {
			if i >= len(b) || b[i] != '"' {
				return 0, false
			}
			var ok bool
			i, ok = validJSONString(b, i)
			if !ok {
				return 0, false
			}
			i = skipSpace(b, i)
			if i >= len(b) || b[i] != ':' {
				return 0, false
			}
			i = skipSpace(b, i+1)
			i, ok = validJSONValue(b, i, depth+1)
			if !ok {
				return 0, false
			}
			i = skipSpace(b, i)
			if i >= len(b) {
				return 0, false
			}
			if b[i] == '}' {
				return i + 1, true
			}
			if b[i] != ',' {
				return 0, false
			}
			i = skipSpace(b, i+1)
		}
	case '[':
		if depth >= maxJSONValidDepth {
			return 0, false
		}
		i = skipSpace(b, i+1)
		if i < len(b) && b[i] == ']' {
			return i + 1, true
		}
		for {
			var ok bool
			i, ok = validJSONValue(b, i, depth+1)
			if !ok {
				return 0, false
			}
			i = skipSpace(b, i)
			if i >= len(b) {
				return 0, false
			}
			if b[i] == ']' {
				return i + 1, true
			}
			if b[i] != ',' {
				return 0, false
			}
			i = skipSpace(b, i+1)
		}
	case 't':
		if i+4 <= len(b) && b[i+1] == 'r' && b[i+2] == 'u' && b[i+3] == 'e' {
			return i + 4, true
		}
		return 0, false
	case 'f':
		if i+5 <= len(b) && b[i+1] == 'a' && b[i+2] == 'l' && b[i+3] == 's' && b[i+4] == 'e' {
			return i + 5, true
		}
		return 0, false
	case 'n':
		if i+4 <= len(b) && b[i+1] == 'u' && b[i+2] == 'l' && b[i+3] == 'l' {
			return i + 4, true
		}
		return 0, false
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return validJSONNumber(b, i)
	default:
		return 0, false
	}
}

// validJSONString validates a JSON string literal starting at b[i] == '"' and
// returns the index immediately after the closing quote.
func validJSONString(b []byte, i int) (int, bool) {
	if i >= len(b) || b[i] != '"' {
		return 0, false
	}
	i++
	n := len(b)
	for {
		// Fast 8-byte SWAR scan over printable ASCII without '"' (0x22) or '\\' (0x5c).
		for i+8 <= n {
			w := binary.LittleEndian.Uint64(b[i:])
			if w&0x8080808080808080 != 0 {
				break
			}
			// Every lane is 0x00..0x7f, so subtracting 0x20 sets the high bit iff lane < 0x20.
			hasCtrl := (w - 0x2020202020202020) & 0x8080808080808080
			xq := w ^ 0x2222222222222222
			hasQuote := (xq - 0x0101010101010101) &^ xq & 0x8080808080808080
			xb := w ^ 0x5c5c5c5c5c5c5c5c
			hasSlash := (xb - 0x0101010101010101) &^ xb & 0x8080808080808080
			if (hasCtrl | hasQuote | hasSlash) != 0 {
				break
			}
			i += 8
		}
		if i >= n {
			return 0, false
		}
		c := b[i]
		if c == '"' {
			return i + 1, true
		}
		if c < 0x20 {
			return 0, false
		}
		if c == '\\' {
			i++
			if i >= n {
				return 0, false
			}
			switch b[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i++
			case 'u':
				if i+4 >= n || !isJSONHex(b[i+1]) || !isJSONHex(b[i+2]) || !isJSONHex(b[i+3]) || !isJSONHex(b[i+4]) {
					return 0, false
				}
				i += 5
			default:
				return 0, false
			}
			continue
		}
		i++
	}
}

func validJSONNumber(b []byte, i int) (int, bool) {
	n := len(b)
	if i < n && b[i] == '-' {
		i++
	}
	if i >= n {
		return 0, false
	}
	if b[i] == '0' {
		i++
	} else if b[i] >= '1' && b[i] <= '9' {
		i++
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return 0, false
	}
	if i < n && b[i] == '.' {
		i++
		if i >= n || b[i] < '0' || b[i] > '9' {
			return 0, false
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i < n && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < n && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i >= n || b[i] < '0' || b[i] > '9' {
			return 0, false
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	return i, true
}
