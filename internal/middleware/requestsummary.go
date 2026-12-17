package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"
)

// RequestSummary is the small set of top-level request fields the gateway
// needs before forwarding: model permissions, client identity, chat parameters
// and the OpenAI fast-path check. It is decoded lazily without building a
// map[string]any, which keeps large nested bodies (messages, tools, images) out
// of the allocation path for plain passthrough requests.
type RequestSummary struct {
	Model       string
	Stream      bool
	StreamKnown bool
	HasMessages bool
	Temperature *float64
	MaxTokens   *int
	User        string
	UserID      string
}

// RequestSummaryFrom returns the lazily decoded summary, or ok=false when the
// body is empty, invalid JSON, or not a JSON object.
func RequestSummaryFrom(ctx context.Context) (RequestSummary, bool) {
	body, ok := ctx.Value(parsedBodyKey).(*parsedBody)
	if !ok {
		return RequestSummary{}, false
	}
	return body.requestSummary()
}

func (b *parsedBody) requestSummary() (RequestSummary, bool) {
	b.summaryOnce.Do(func() {
		raw := bytes.TrimSpace(b.raw)
		if len(raw) == 0 || raw[0] != '{' {
			return
		}
		if summary, ok, handled := fastRequestSummary(raw); handled {
			b.summary = summary
			b.summaryOK = ok
			return
		}
		var fields summaryFields
		if err := json.Unmarshal(raw, &fields); err != nil {
			return
		}
		b.summary = fields.summary()
		b.summaryOK = true
	})
	return b.summary, b.summaryOK
}

// fastRequestSummary extracts the top-level fields without decoding the body
// through encoding/json. Large agent requests carry megabytes of nested
// messages/tools; scanning past them structurally avoids the generic decoder's
// per-value overhead and keeps the summary path allocation-free for the nested
// content. Anything outside the simple grammar (escapes in extracted strings,
// duplicate or differently-cased known keys, unusual syntax) returns
// handled=false so the exact encoding/json path handles it.
func fastRequestSummary(raw []byte) (RequestSummary, bool, bool) {
	p := fastJSONScanner{data: raw}
	p.skipSpace()
	if p.pos >= len(p.data) || p.data[p.pos] != '{' {
		return RequestSummary{}, false, false
	}
	p.pos++
	p.skipSpace()

	var (
		summary      RequestSummary
		seen         uint32
		streamSeen   bool
		streamValid  bool
		streamValue  bool
		hasMessages  bool
		temperature  *float64
		maxTokens    *int
		userID       string
		userIDSet    bool
		metadataSeen bool
	)
	if p.pos < len(p.data) && p.data[p.pos] == '}' {
		p.pos++
		p.skipSpace()
		if p.pos != len(p.data) {
			return RequestSummary{}, false, false
		}
		summary.StreamKnown = true
		return summary, true, true
	}
	for {
		key, ok := p.scanKey()
		if !ok {
			return RequestSummary{}, false, false
		}
		p.skipSpace()
		if p.pos >= len(p.data) || p.data[p.pos] != ':' {
			return RequestSummary{}, false, false
		}
		p.pos++
		p.skipSpace()

		fieldBit, known := summaryFieldBit(key)
		if known {
			if seen&fieldBit != 0 {
				return RequestSummary{}, false, false
			}
			seen |= fieldBit
		} else if matchesSummaryFieldFold(key) {
			return RequestSummary{}, false, false
		}

		switch {
		case key == "model":
			value, isString, ok := p.scanStringValue()
			if !ok {
				return RequestSummary{}, false, false
			}
			if isString {
				summary.Model = value
			}
		case key == "stream":
			streamSeen = true
			if literal, kind, ok := p.scanLiteralOrValue(); !ok {
				return RequestSummary{}, false, false
			} else if kind == literalBool {
				streamValue = literal
				streamValid = true
			}
		case key == "messages":
			if p.pos >= len(p.data) {
				return RequestSummary{}, false, false
			}
			if p.data[p.pos] == '[' {
				arrayStart := p.pos
				p.pos++
				p.skipSpace()
				hasMessages = p.pos < len(p.data) && p.data[p.pos] != ']'
				p.pos = arrayStart
				if !p.skipValue(0) {
					return RequestSummary{}, false, false
				}
			} else if !p.skipValue(0) {
				return RequestSummary{}, false, false
			}
		case key == "temperature" || key == "max_tokens":
			value, kind, ok := p.scanNumberValue()
			if !ok {
				return RequestSummary{}, false, false
			}
			if kind == numberValue {
				if key == "temperature" {
					temperature = &value
				} else {
					max := int(value)
					maxTokens = &max
				}
			}
		case key == "user":
			value, isString, ok := p.scanStringValue()
			if !ok {
				return RequestSummary{}, false, false
			}
			if isString {
				summary.User = value
			}
		case key == "metadata":
			metadataSeen = true
			value, ok := p.scanMetadataUserID()
			if !ok {
				return RequestSummary{}, false, false
			}
			userID = value
			userIDSet = true
		default:
			if !p.skipValue(0) {
				return RequestSummary{}, false, false
			}
		}
		p.skipSpace()
		if p.pos >= len(p.data) {
			return RequestSummary{}, false, false
		}
		switch p.data[p.pos] {
		case ',':
			p.pos++
			p.skipSpace()
		case '}':
			p.pos++
			p.skipSpace()
			if p.pos != len(p.data) {
				return RequestSummary{}, false, false
			}
			summary.Stream = streamValue
			summary.StreamKnown = !streamSeen || streamValid
			summary.HasMessages = hasMessages
			summary.Temperature = temperature
			summary.MaxTokens = maxTokens
			if metadataSeen && userIDSet {
				summary.UserID = userID
			}
			return summary, true, true
		default:
			return RequestSummary{}, false, false
		}
	}
}

func summaryFieldBit(key string) (uint32, bool) {
	switch key {
	case "model":
		return 1 << 0, true
	case "stream":
		return 1 << 1, true
	case "messages":
		return 1 << 2, true
	case "temperature":
		return 1 << 3, true
	case "max_tokens":
		return 1 << 4, true
	case "user":
		return 1 << 5, true
	case "metadata":
		return 1 << 6, true
	default:
		return 0, false
	}
}

func matchesSummaryFieldFold(key string) bool {
	return strings.EqualFold(key, "model") || strings.EqualFold(key, "stream") ||
		strings.EqualFold(key, "messages") || strings.EqualFold(key, "temperature") ||
		strings.EqualFold(key, "max_tokens") || strings.EqualFold(key, "user") ||
		strings.EqualFold(key, "metadata")
}

type numberKind int

const (
	numberOther numberKind = iota
	numberValue
	literalBool

	literalOther
)

// fastJSONScanner is a minimal validating scanner over JSON bytes. It only
// implements enough to skip values safely; callers fall back to encoding/json
// whenever the body needs richer semantics.
type fastJSONScanner struct {
	data []byte
	pos  int
}

func (p *fastJSONScanner) skipSpace() {
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *fastJSONScanner) scanKey() (string, bool) {
	if p.pos >= len(p.data) || p.data[p.pos] != '"' {
		return "", false
	}
	start := p.pos
	end, escaped, ok := p.skipString()
	if !ok || escaped {
		return "", false
	}
	return string(p.data[start+1 : end]), true
}

// skipKey validates and consumes a JSON object key without allocating it; for
// nested values the relay never needs the key text.
func (p *fastJSONScanner) skipKey() bool {
	if p.pos >= len(p.data) || p.data[p.pos] != '"' {
		return false
	}
	_, _, ok := p.skipString()
	return ok
}

// scanStringValue reads a string value (or skips a non-string value). When the
// value is a string with escapes it returns ok=false so the caller falls back
// to encoding/json for exact unescaping.
func (p *fastJSONScanner) scanStringValue() (string, bool, bool) {
	if p.pos < len(p.data) && p.data[p.pos] == '"' {
		start := p.pos
		end, escaped, ok := p.skipString()
		if !ok || escaped {
			return "", false, false
		}
		return string(p.data[start+1 : end]), true, true
	}
	if !p.skipValue(0) {
		return "", false, false
	}
	return "", false, true
}

func (p *fastJSONScanner) scanNumberValue() (float64, numberKind, bool) {
	if p.pos >= len(p.data) {
		return 0, numberOther, false
	}
	if p.data[p.pos] == 'n' { // null
		if p.consumeLiteral("null") {
			return 0, numberOther, true
		}
		return 0, numberOther, false
	}
	if p.data[p.pos] != '-' && (p.data[p.pos] < '0' || p.data[p.pos] > '9') {
		if !p.skipValue(0) {
			return 0, numberOther, false
		}
		return 0, numberOther, true
	}
	start := p.pos
	if !p.skipNumber() {
		return 0, numberOther, false
	}
	value, err := strconv.ParseFloat(string(p.data[start:p.pos]), 64)
	if err != nil {
		return 0, numberOther, false
	}
	return value, numberValue, true
}

func (p *fastJSONScanner) scanLiteralOrValue() (bool, numberKind, bool) {
	if p.pos >= len(p.data) {
		return false, literalOther, false
	}
	if p.consumeLiteral("true") {
		return true, literalBool, true
	}
	if p.consumeLiteral("false") {
		return false, literalBool, true
	}
	if p.consumeLiteral("null") {
		return false, literalOther, true
	}
	if !p.skipValue(0) {
		return false, literalOther, false
	}
	return false, literalOther, true
}

func (p *fastJSONScanner) consumeLiteral(literal string) bool {
	if p.pos+len(literal) > len(p.data) || string(p.data[p.pos:p.pos+len(literal)]) != literal {
		return false
	}
	p.pos += len(literal)
	return true
}

// scanMetadataUserID reads metadata.user_id, skipping other metadata fields.
func (p *fastJSONScanner) scanMetadataUserID() (string, bool) {
	if p.pos >= len(p.data) {
		return "", false
	}
	if p.data[p.pos] != '{' {
		if !p.skipValue(0) {
			return "", false
		}
		return "", true
	}
	p.pos++
	p.skipSpace()
	userID := ""
	seenUserID := false
	if p.pos < len(p.data) && p.data[p.pos] == '}' {
		p.pos++
		return "", true
	}
	for {
		if p.pos >= len(p.data) || p.data[p.pos] != '"' {
			return "", false
		}
		keyStart := p.pos + 1
		keyEnd, escaped, ok := p.skipString()
		if !ok || escaped {
			return "", false
		}
		key := p.data[keyStart:keyEnd]
		p.skipSpace()
		if p.pos >= len(p.data) || p.data[p.pos] != ':' {
			return "", false
		}
		p.pos++
		p.skipSpace()
		if bytes.Equal(key, []byte("user_id")) {
			if seenUserID {
				return "", false
			}
			seenUserID = true
			value, isString, ok := p.scanStringValue()
			if !ok {
				return "", false
			}
			if isString {
				userID = value
			}
		} else if bytes.EqualFold(key, []byte("user_id")) {
			return "", false
		} else if !p.skipValue(0) {
			return "", false
		}
		p.skipSpace()
		if p.pos >= len(p.data) {
			return "", false
		}
		switch p.data[p.pos] {
		case ',':
			p.pos++
			p.skipSpace()
		case '}':
			p.pos++
			return userID, true
		default:
			return "", false
		}
	}
}

// skipString consumes a JSON string starting at p.pos and returns the index of
// its closing quote (exclusive of the quotes) and whether it contains escapes.
func (p *fastJSONScanner) skipString() (int, bool, bool) {
	if p.pos >= len(p.data) || p.data[p.pos] != '"' {
		return 0, false, false
	}
	p.pos++
	escaped := false
	for p.pos < len(p.data) {
		c := p.data[p.pos]
		switch {
		case c == '"':
			end := p.pos
			p.pos++
			return end, escaped, true
		case c == '\\':
			escaped = true
			p.pos++
			if p.pos >= len(p.data) {
				return 0, false, false
			}
			switch p.data[p.pos] {
			case 'u':
				if p.pos+4 >= len(p.data) {
					return 0, false, false
				}
				for i := 1; i <= 4; i++ {
					if !isHexDigit(p.data[p.pos+i]) {
						return 0, false, false
					}
				}
				p.pos += 5
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				p.pos++
			default:
				return 0, false, false
			}
		case c < 0x20:
			return 0, false, false
		default:
			p.pos++
		}
	}
	return 0, false, false
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func (p *fastJSONScanner) skipNumber() bool {
	start := p.pos
	if p.pos < len(p.data) && p.data[p.pos] == '-' {
		p.pos++
	}
	if p.pos >= len(p.data) {
		return false
	}
	if p.data[p.pos] == '0' {
		p.pos++
	} else if p.data[p.pos] >= '1' && p.data[p.pos] <= '9' {
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	} else {
		return false
	}
	if p.pos < len(p.data) && p.data[p.pos] == '.' {
		p.pos++
		if p.pos >= len(p.data) || p.data[p.pos] < '0' || p.data[p.pos] > '9' {
			return false
		}
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	}
	if p.pos < len(p.data) && (p.data[p.pos] == 'e' || p.data[p.pos] == 'E') {
		p.pos++
		if p.pos < len(p.data) && (p.data[p.pos] == '+' || p.data[p.pos] == '-') {
			p.pos++
		}
		if p.pos >= len(p.data) || p.data[p.pos] < '0' || p.data[p.pos] > '9' {
			return false
		}
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	}
	return p.pos > start
}

func (p *fastJSONScanner) skipValue(depth int) bool {
	if depth > 200 || p.pos >= len(p.data) {
		return false
	}
	switch p.data[p.pos] {
	case '"':
		_, _, ok := p.skipString()
		return ok
	case '{':
		p.pos++
		p.skipSpace()
		if p.pos < len(p.data) && p.data[p.pos] == '}' {
			p.pos++
			return true
		}
		for {
			if !p.skipKey() {
				return false
			}
			p.skipSpace()
			if p.pos >= len(p.data) || p.data[p.pos] != ':' {
				return false
			}
			p.pos++
			p.skipSpace()
			if !p.skipValue(depth + 1) {
				return false
			}
			p.skipSpace()
			if p.pos >= len(p.data) {
				return false
			}
			switch p.data[p.pos] {
			case ',':
				p.pos++
				p.skipSpace()
			case '}':
				p.pos++
				return true
			default:
				return false
			}
		}
	case '[':
		p.pos++
		p.skipSpace()
		if p.pos < len(p.data) && p.data[p.pos] == ']' {
			p.pos++
			return true
		}
		for {
			if !p.skipValue(depth + 1) {
				return false
			}
			p.skipSpace()
			if p.pos >= len(p.data) {
				return false
			}
			switch p.data[p.pos] {
			case ',':
				p.pos++
				p.skipSpace()
			case ']':
				p.pos++
				return true
			default:
				return false
			}
		}
	case 't':
		return p.consumeLiteral("true")
	case 'f':
		return p.consumeLiteral("false")
	case 'n':
		return p.consumeLiteral("null")
	default:
		return p.skipNumber()
	}
}

type summaryFields struct {
	Model       optionalString   `json:"model"`
	Stream      optionalBool     `json:"stream"`
	Messages    messagesPresence `json:"messages"`
	Temperature optionalNumber   `json:"temperature"`
	MaxTokens   optionalNumber   `json:"max_tokens"`
	User        optionalString   `json:"user"`
	Metadata    metadataFields   `json:"metadata"`
}

func (f summaryFields) summary() RequestSummary {
	summary := RequestSummary{
		Model:       f.Model.value,
		Stream:      f.Stream.value,
		StreamKnown: !f.Stream.present || f.Stream.valid,
		HasMessages: f.Messages.nonEmpty,
		User:        f.User.value,
		UserID:      f.Metadata.UserID.value,
	}
	if f.Temperature.set {
		value := f.Temperature.value
		summary.Temperature = &value
	}
	if f.MaxTokens.set {
		value := int(f.MaxTokens.value)
		summary.MaxTokens = &value
	}
	return summary
}

// optionalString accepts a JSON string and silently ignores other types, which
// mirrors the previous map[string]any type assertions.
type optionalString struct {
	value string
	set   bool
}

func (s *optionalString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, jsonNull) {
		return nil
	}
	var value string
	if json.Unmarshal(trimmed, &value) == nil {
		s.value = value
		s.set = true
	}
	return nil
}

// optionalBool behaves like optionalString for booleans. present and valid are
// tracked separately so an invalid stream value ("yes", null) is not mistaken
// for an absent (false) flag by the raw-body fast path.
type optionalBool struct {
	value   bool
	present bool
	valid   bool
}

func (b *optionalBool) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil
	}
	if bytes.Equal(trimmed, jsonNull) {
		b.present = true
		return nil
	}
	var value bool
	if json.Unmarshal(trimmed, &value) == nil {
		b.value = value
		b.present = true
		b.valid = true
	} else {
		b.present = true
	}
	return nil
}

// optionalNumber accepts a JSON number; non-numbers are ignored.
type optionalNumber struct {
	value float64
	set   bool
}

func (n *optionalNumber) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, jsonNull) {
		return nil
	}
	var value float64
	if json.Unmarshal(trimmed, &value) == nil {
		n.value = value
		n.set = true
	}
	return nil
}

// messagesPresence checks that messages is a non-empty array without copying
// or decoding its contents.
type messagesPresence struct {
	nonEmpty bool
}

func (m *messagesPresence) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil
	}
	// The whole body was already syntax-checked, so the first non-space byte
	// after '[' is the closing bracket exactly when the array is empty.
	rest := bytes.TrimSpace(trimmed[1:])
	m.nonEmpty = len(rest) > 0 && rest[0] != ']'
	return nil
}

// metadataFields extracts metadata.user_id and ignores metadata values that are
// not objects.
type metadataFields struct {
	UserID optionalString `json:"user_id"`
}

func (m *metadataFields) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	type plain metadataFields
	var value plain
	if err := json.Unmarshal(trimmed, &value); err == nil {
		*m = metadataFields(value)
	}
	return nil
}

var jsonNull = []byte("null")
