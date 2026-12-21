// Composed sensor schemas.
//
// A SensorLink sensor channel names the format of its samples with a schema,
// such as "wendy.temperature.celsius.f32le.v1". A composed schema packs
// several values into one sample instead. It lists them between brackets,
// separated by commas, with no spaces:
//
//	[cpu_temp@0:wendy.temperature.celsius.f32le.v1,encoder@64.12:wendy.raw.i32le.v1,push_button@76.1:wendy.raw.bool.v1]
//
// Each field is name@address:schema:
//
//   - name names the value. It is unique in the schema.
//   - address says where the value is, in bits: index or index.length.
//     index is the field's first bit, and length is how many bits it takes.
//     With no length, the field takes the full width of its schema: 32 bits
//     for a float32.
//   - schema is the value's type: the schema a channel sending only that
//     value would have. The field is decoded as a sample of that schema.
//
// Bits are counted from the start of the sample, least significant bit
// first: bit n is bit (n mod 8) of byte (n div 8), and a field's first bit is
// its least significant bit. Put another way: read the sample as one
// little-endian integer, shift it right by index, and keep the low length
// bits. A field whose schema is big-endian counts the other way: bit n is
// bit (7 - n mod 8) of byte (n div 8), and its first bit is its most
// significant.
//
// A field shorter than the width of its schema holds the value's low bits.
// The receiver sign-extends a signed integer and zero-extends an unsigned
// one. A bool is true when any of its bits is set. A float cannot be cut, so
// it always takes its full width.
//
// Fields must not overlap. They may come in any order and leave gaps. The
// sender sets the bits no field uses to 0, and the receiver ignores them. The
// sample runs to the last bit any field uses, rounded up to a whole byte,
// and sample_bytes in the manifest gives its length.

package sensorlink

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// ComposedField is one value of a composed schema.
type ComposedField struct {
	Name string
	// Index is the field's first bit.
	Index int
	// Length is how many bits the field takes. 0 means the full width of
	// Schema.
	Length int
	// Schema is the value's type, such as "wendy.raw.i32le.v1".
	Schema string
}

// ParseComposedSchema returns the fields of a composed schema, in the
// schema's order, or an error saying what is wrong with it. A plain schema
// such as "wendy.imu.v1" is an error too.
//
// Overlapping fields are not detected: the width of a field with no length
// depends on its schema, which this function does not know.
func ParseComposedSchema(schema string) ([]ComposedField, error) {
	inner, ok := strings.CutPrefix(schema, "[")
	if ok {
		inner, ok = strings.CutSuffix(inner, "]")
	}
	if !ok {
		return nil, errors.New("not a composed schema: it is not between brackets")
	}
	if inner == "" {
		return nil, errors.New("composed schema has no fields")
	}
	parts := strings.Split(inner, ",")
	fields := make([]ComposedField, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		f, err := parseComposedField(part)
		if err != nil {
			return nil, fmt.Errorf("composed schema field %q: %w", part, err)
		}
		if seen[f.Name] {
			return nil, fmt.Errorf("composed schema field %q: the name %q is already used", part, f.Name)
		}
		seen[f.Name] = true
		fields = append(fields, f)
	}
	return fields, nil
}

// parseComposedField parses one name@address:schema field.
func parseComposedField(s string) (ComposedField, error) {
	name, rest, ok := strings.Cut(s, "@")
	if !ok {
		return ComposedField{}, errors.New("no @ before the address")
	}
	if name == "" {
		return ComposedField{}, errors.New("no name")
	}
	address, schema, ok := strings.Cut(rest, ":")
	if !ok {
		return ComposedField{}, errors.New("no : before the schema")
	}
	if schema == "" {
		return ComposedField{}, errors.New("no schema")
	}
	if strings.IndexFunc(name, unicode.IsSpace) >= 0 || strings.IndexFunc(schema, unicode.IsSpace) >= 0 {
		return ComposedField{}, errors.New("whitespace in name or schema")
	}
	index, length, hasLength := strings.Cut(address, ".")
	f := ComposedField{Name: name, Schema: schema}
	var err error
	if f.Index, err = parseBitCount(index); err != nil {
		return ComposedField{}, fmt.Errorf("index: %w", err)
	}
	if hasLength {
		if f.Length, err = parseBitCount(length); err != nil {
			return ComposedField{}, fmt.Errorf("length: %w", err)
		}
		// 0 stands for "the full width of the schema", written with no
		// length.
		if f.Length == 0 {
			return ComposedField{}, errors.New("length is 0")
		}
	}
	return f, nil
}

// parseBitCount parses a decimal number of bits. Signs are refused.
func parseBitCount(s string) (int, error) {
	n, err := strconv.ParseUint(s, 10, 31)
	if err != nil {
		return 0, fmt.Errorf("%q is not a number of bits", s)
	}
	return int(n), nil
}
