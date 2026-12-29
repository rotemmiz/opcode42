package session

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

// CompactV2InstructionJSON encodes an instruction as JSON.stringify would after parsing.
func CompactV2InstructionJSON(raw json.RawMessage) (json.RawMessage, error) {
	return encodeV2InstructionJSON(raw, false)
}

func canonicalV2InstructionJSON(raw json.RawMessage) (json.RawMessage, error) {
	return encodeV2InstructionJSON(raw, true)
}

func encodeV2InstructionJSON(raw json.RawMessage, canonical bool) (json.RawMessage, error) {
	if !json.Valid(raw) {
		return nil, errors.New("invalid instruction JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	encoded := (instructionJSON{raw: raw, decoder: decoder, canonical: canonical}).read()
	if encoded == nil {
		return nil, errors.New("instruction JSON contains a non-finite number")
	}
	return encoded, nil
}

type instructionJSON struct {
	raw       json.RawMessage
	decoder   *json.Decoder
	canonical bool
}

// Nil denotes a non-finite number or a container retaining one after duplicate keys resolve.
func (doc instructionJSON) read() json.RawMessage {
	start := doc.decoder.InputOffset()
	token, err := doc.decoder.Token()
	if err != nil {
		return nil
	}
	switch value := token.(type) {
	case nil:
		return json.RawMessage(`null`)
	case bool:
		return strconv.AppendBool(nil, value)
	case string:
		encoded, _ := doc.readString(start, false)
		return encoded
	case json.Number:
		n, err := value.Float64()
		if err != nil || math.IsInf(n, 0) {
			return nil
		}
		if n == 0 {
			return json.RawMessage(`0`)
		}
		encoded, _ := json.Marshal(n)
		return encoded
	case json.Delim:
		if value == '{' {
			return doc.readObject()
		}
		return doc.readArray()
	default:
		return nil
	}
}

func (doc instructionJSON) readArray() json.RawMessage {
	encoded := []byte{'['}
	valid := true
	for doc.decoder.More() {
		value := doc.read()
		if value == nil {
			valid = false
		}
		if len(encoded) > 1 {
			encoded = append(encoded, ',')
		}
		encoded = append(encoded, value...)
	}
	_, err := doc.decoder.Token()
	if err != nil || !valid {
		return nil
	}
	return append(encoded, ']')
}

func (doc instructionJSON) readObject() json.RawMessage {
	type member struct {
		key, value json.RawMessage
		index      uint64
		units      []uint16
	}
	var members []member
	positions := make(map[string]int)
	for doc.decoder.More() {
		start := doc.decoder.InputOffset()
		token, err := doc.decoder.Token()
		if err != nil {
			return nil
		}
		key, units := doc.readString(start, doc.canonical)
		value := doc.read()
		if existing, ok := positions[string(key)]; ok {
			members[existing].value = value
			continue
		}
		index := uint64(math.MaxUint32)
		name := token.(string)
		if parsed, err := strconv.ParseUint(name, 10, 32); err == nil && strconv.FormatUint(parsed, 10) == name {
			index = parsed
		}
		positions[string(key)] = len(members)
		members = append(members, member{key: key, value: value, index: index, units: units})
	}
	if _, err := doc.decoder.Token(); err != nil {
		return nil
	}
	if doc.canonical {
		slices.SortFunc(members, func(a, b member) int { return slices.Compare(a.units, b.units) })
	} else {
		// JSON.stringify visits array-index properties before other keys in insertion order.
		slices.SortStableFunc(members, func(a, b member) int { return cmp.Compare(a.index, b.index) })
	}
	encoded := []byte{'{'}
	for i, entry := range members {
		if entry.value == nil {
			return nil
		}
		if i > 0 {
			encoded = append(encoded, ',')
		}
		encoded = append(encoded, entry.key...)
		encoded = append(encoded, ':')
		encoded = append(encoded, entry.value...)
	}
	return append(encoded, '}')
}

func (doc instructionJSON) readString(start int64, ordering bool) (json.RawMessage, []uint16) {
	// Start can point at the previous token's end, before a colon or comma.
	// Use the raw token to retain lone UTF-16 surrogates, which Go strings replace on decode.
	token := doc.raw[start:doc.decoder.InputOffset()]
	remaining := token[bytes.IndexByte(token, '"')+1 : len(token)-1]
	encoded := []byte{'"'}
	var units []uint16
	for len(remaining) > 0 {
		var character rune
		character, remaining = decodeInstructionCharacter(remaining)
		encoded = appendInstructionCharacter(encoded, character)
		if !ordering {
			continue
		}
		if character > 0xffff {
			high, low := utf16.EncodeRune(character)
			units = append(units, uint16(high), uint16(low))
		} else {
			units = append(units, uint16(character))
		}
	}
	return append(encoded, '"'), units
}

func decodeInstructionCharacter(raw []byte) (rune, []byte) {
	if raw[0] != '\\' {
		character, size := utf8.DecodeRune(raw)
		return character, raw[size:]
	}
	switch raw[1] {
	case 'b':
		return '\b', raw[2:]
	case 't':
		return '\t', raw[2:]
	case 'n':
		return '\n', raw[2:]
	case 'f':
		return '\f', raw[2:]
	case 'r':
		return '\r', raw[2:]
	case 'u':
		unit, _ := strconv.ParseUint(string(raw[2:6]), 16, 16)
		rest := raw[6:]
		if unit >= 0xd800 && unit <= 0xdbff && len(rest) >= 6 && rest[0] == '\\' && rest[1] == 'u' {
			low, _ := strconv.ParseUint(string(rest[2:6]), 16, 16)
			if low >= 0xdc00 && low <= 0xdfff {
				return utf16.DecodeRune(rune(unit), rune(low)), rest[6:]
			}
		}
		return rune(unit), rest
	default:
		return rune(raw[1]), raw[2:]
	}
}

func appendInstructionCharacter(encoded []byte, character rune) []byte {
	switch character {
	case '\b':
		return append(encoded, `\b`...)
	case '\t':
		return append(encoded, `\t`...)
	case '\n':
		return append(encoded, `\n`...)
	case '\f':
		return append(encoded, `\f`...)
	case '\r':
		return append(encoded, `\r`...)
	case '\\', '"':
		return append(encoded, '\\', byte(character))
	}
	if character < 0x20 || utf16.IsSurrogate(character) {
		const hex = "0123456789abcdef"
		return append(encoded, '\\', 'u', hex[character>>12], hex[character>>8&0xf], hex[character>>4&0xf], hex[character&0xf])
	}
	return utf8.AppendRune(encoded, character)
}
