package agent

import (
	"encoding/json"
	"strconv"
	"unicode/utf8"
)

// summaryExtractor incrementally extracts the string value of the top-level
// "summary" field from streamed complete_task JSON arguments. It tolerates
// chunks that split anywhere, including inside escapes and UTF-8 sequences.
type summaryExtractor struct {
	state summaryState

	keyRaw       []byte
	keyEscaped   bool
	keyOverflow  bool
	keyIsSummary bool

	escapeBuf []byte

	skipDepth    int
	skipInString bool
	skipEscaped  bool

	outBuf []byte
}

type summaryState int

const (
	summaryBeforeObject summaryState = iota
	summaryKeyOrEnd
	summaryKey
	summaryColon
	summaryValue
	summaryString
	summarySkippingString
	summarySkippingContainer
	summarySkippingPrimitive
	summaryAfterValue
	summaryDone
)

func newSummaryExtractor() *summaryExtractor {
	return &summaryExtractor{state: summaryBeforeObject}
}

func decodeJSONStringRaw(raw []byte) string {
	var s string
	if err := json.Unmarshal([]byte(`"`+string(raw)+`"`), &s); err == nil {
		return s
	}
	return string(raw)
}

func (e *summaryExtractor) escapeComplete() bool {
	if len(e.escapeBuf) < 2 {
		return false
	}
	if e.escapeBuf[1] != 'u' {
		return true
	}
	if len(e.escapeBuf) < 6 {
		return false
	}
	cp, err := strconv.ParseUint(string(e.escapeBuf[2:6]), 16, 16)
	if err != nil {
		return true
	}
	if cp >= 0xD800 && cp <= 0xDBFF {
		if len(e.escapeBuf) == 6 {
			return false
		}
		if len(e.escapeBuf) == 7 {
			return e.escapeBuf[6] != '\\'
		}
		if len(e.escapeBuf) >= 8 && (e.escapeBuf[6] != '\\' || e.escapeBuf[7] != 'u') {
			return true
		}
		return len(e.escapeBuf) >= 12
	}
	return true
}

func (e *summaryExtractor) feed(b byte) {
	switch e.state {
	case summaryBeforeObject:
		if b == '{' {
			e.state = summaryKeyOrEnd
		}
	case summaryKeyOrEnd:
		switch b {
		case ' ', '\t', '\r', '\n':
		case '}':
			e.state = summaryDone
		case '"':
			e.keyRaw = e.keyRaw[:0]
			e.keyEscaped = false
			e.keyOverflow = false
			e.state = summaryKey
		}
	case summaryKey:
		if e.keyEscaped {
			e.appendKeyByte(b)
			e.keyEscaped = false
			return
		}
		switch b {
		case '\\':
			e.appendKeyByte(b)
			e.keyEscaped = true
		case '"':
			e.keyIsSummary = !e.keyOverflow && decodeJSONStringRaw(e.keyRaw) == "summary"
			e.state = summaryColon
		default:
			e.appendKeyByte(b)
		}
	case summaryColon:
		if b == ':' {
			e.state = summaryValue
		}
	case summaryValue:
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			return
		}
		if b == '"' {
			if e.keyIsSummary {
				e.state = summaryString
			} else {
				e.skipInString = true
				e.skipEscaped = false
				e.state = summarySkippingString
			}
			return
		}
		if b == '{' || b == '[' {
			e.skipDepth = 1
			e.skipInString = false
			e.skipEscaped = false
			e.state = summarySkippingContainer
			return
		}
		e.state = summarySkippingPrimitive
		if b == ',' {
			e.state = summaryKeyOrEnd
		} else if b == '}' {
			e.state = summaryDone
		}
	case summaryString:
		if len(e.escapeBuf) > 0 {
			e.escapeBuf = append(e.escapeBuf, b)
			if e.escapeComplete() {
				e.outBuf = append(e.outBuf, decodeJSONStringRaw(e.escapeBuf)...)
				e.escapeBuf = e.escapeBuf[:0]
			}
			return
		}
		switch b {
		case '\\':
			e.escapeBuf = append(e.escapeBuf[:0], b)
		case '"':
			e.state = summaryAfterValue
		default:
			e.outBuf = append(e.outBuf, b)
		}
	case summarySkippingString:
		if e.skipEscaped {
			e.skipEscaped = false
			return
		}
		switch b {
		case '\\':
			e.skipEscaped = true
		case '"':
			e.state = summaryAfterValue
		}
	case summarySkippingContainer:
		if e.skipInString {
			if e.skipEscaped {
				e.skipEscaped = false
				return
			}
			switch b {
			case '\\':
				e.skipEscaped = true
			case '"':
				e.skipInString = false
			}
			return
		}
		switch b {
		case '"':
			e.skipInString = true
		case '{', '[':
			e.skipDepth++
		case '}', ']':
			e.skipDepth--
			if e.skipDepth == 0 {
				e.state = summaryAfterValue
			}
		}
	case summarySkippingPrimitive:
		switch b {
		case ',':
			e.state = summaryKeyOrEnd
		case '}':
			e.state = summaryDone
		}
	case summaryAfterValue:
		switch b {
		case ' ', '\t', '\r', '\n':
		case ',':
			e.state = summaryKeyOrEnd
		case '}':
			e.state = summaryDone
		}
	case summaryDone:
	}
}

func (e *summaryExtractor) appendKeyByte(b byte) {
	if len(e.keyRaw) >= 64 {
		e.keyOverflow = true
		return
	}
	e.keyRaw = append(e.keyRaw, b)
}

// Feed consumes one raw arguments chunk and returns any newly decoded summary
// text on a valid UTF-8 boundary.
func (e *summaryExtractor) Feed(chunk string) string {
	for i := 0; i < len(chunk); i++ {
		e.feed(chunk[i])
	}
	if len(e.outBuf) == 0 {
		return ""
	}
	cut := len(e.outBuf)
	for cut > 0 && !utf8.Valid(e.outBuf[:cut]) {
		cut--
	}
	if cut == 0 {
		return ""
	}
	out := string(e.outBuf[:cut])
	rest := append([]byte(nil), e.outBuf[cut:]...)
	e.outBuf = rest
	return out
}
