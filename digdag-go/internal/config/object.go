// Package config reads Digdag's ordered configuration and evaluates task parameters.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

// An override changes a value in place, not its position in the task or
// expression evaluation order. Fields retain the location of the winning key.
type Object struct {
	Fields []Field
	index  map[string]int
}

type Field struct {
	Key   string
	Value any
	File  string
	Line  int
}

func (o *Object) Get(key string) any {
	if i, ok := o.index[key]; ok {
		return o.Fields[i].Value
	}
	return nil
}

func (o *Object) Has(key string) bool {
	_, ok := o.index[key]
	return ok
}

// Nested distinguishes an absent mapping from a malformed one.
func (o *Object) Nested(key string) (*Object, error) {
	if !o.Has(key) {
		return nil, nil
	}
	obj, ok := o.Get(key).(*Object)
	if !ok {
		return nil, fmt.Errorf("%s must be a mapping", key)
	}
	return obj, nil
}

func (o *Object) Set(key string, value any) {
	o.put(Field{Key: key, Value: value})
}

func (o *Object) put(f Field) {
	if i, ok := o.index[f.Key]; ok {
		o.Fields[i] = f
		return
	}
	if o.index == nil {
		o.index = make(map[string]int)
	}
	o.index[f.Key] = len(o.Fields)
	o.Fields = append(o.Fields, f)
}

// Without returns a copy of the affected path only. Task scopes share all
// other mappings, so resetting a nested value cannot change a sibling's input.
func (o *Object) Without(path ...string) *Object {
	if !o.Has(path[0]) {
		return o
	}
	out := &Object{}
	for _, f := range o.Fields {
		if f.Key == path[0] {
			if len(path) == 1 {
				continue
			}
			if child, ok := f.Value.(*Object); ok {
				f.Value = child.Without(path[1:]...)
			}
		}
		out.put(f)
	}
	return out
}

func (o *Object) MarshalJSON() ([]byte, error) {
	// Preserve the encoding used by existing server settings fingerprints.
	return jsonBytes(o, false)
}

func (o *Object) UnmarshalJSON(data []byte) error {
	v, err := DecodeJSON(bytes.NewReader(data))
	if err != nil {
		return err
	}
	obj, ok := v.(*Object)
	if !ok {
		return errors.New("expected a JSON object")
	}
	*o = *obj
	return nil
}

// Merge overlays objects recursively, replacing arrays and scalars. Only
// colliding objects need a new container; task scopes share unmodified values.
func Merge(layers ...*Object) *Object {
	out := &Object{}
	for _, layer := range layers {
		if layer != nil {
			out.merge(layer)
		}
	}
	return out
}

func (o *Object) merge(other *Object) {
	for _, f := range other.Fields {
		if incoming, ok := f.Value.(*Object); ok {
			if old, ok := o.Get(f.Key).(*Object); ok {
				f.Value = Merge(old, incoming)
			}
		}
		o.put(f)
	}
}

// JSON preserves field order across templates, operators and the journal.
// A Go map would sort the keys; HTML escaping would change shell input.
func JSON(value any) (string, error) {
	data, err := jsonBytes(value, true)
	return string(data), err
}

func jsonBytes(value any, javaFloats bool) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	var write func(any) error
	write = func(v any) error {
		switch v := v.(type) {
		case *Object:
			buf.WriteByte('{')
			for i, f := range v.Fields {
				if i > 0 {
					buf.WriteByte(',')
				}
				if err := write(f.Key); err != nil {
					return err
				}
				buf.WriteByte(':')
				if err := write(f.Value); err != nil {
					return err
				}
			}
			buf.WriteByte('}')
		case []any:
			buf.WriteByte('[')
			for i, elem := range v {
				if i > 0 {
					buf.WriteByte(',')
				}
				if err := write(elem); err != nil {
					return err
				}
			}
			buf.WriteByte(']')
		default:
			n, floating := v.(float64)
			if floating && javaFloats {
				// Jackson uses scientific notation outside [0.001, 1e7).
				// Keep the decimal point and omit exponent padding (1.0E7).
				if a := math.Abs(n); a > 0 && a < 1e-3 || a >= 1e7 && a <= math.MaxFloat64 {
					mantissa, exp, _ := strings.Cut(strconv.FormatFloat(n, 'E', -1, 64), "E")
					buf.WriteString(mantissa)
					if !strings.Contains(mantissa, ".") {
						buf.WriteString(".0")
					}
					buf.WriteByte('E')
					if exp[0] == '-' {
						buf.WriteByte('-')
					}
					buf.WriteString(strings.TrimLeft(exp[1:], "0"))
					return nil
				}
			}
			start := buf.Len()
			if err := enc.Encode(v); err != nil {
				return err
			}
			buf.Truncate(buf.Len() - 1) // Encoder appends a newline.
			// Python distinguishes 1.0 from 1, including on replay.
			if floating && bytes.IndexAny(buf.Bytes()[start:], ".e") < 0 {
				buf.WriteString(".0")
			}
		}
		return nil
	}
	if err := write(value); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DecodeJSON uses the same ordered objects as the YAML loader. In particular,
// `+subtask10` must not be sorted ahead of `+subtask2`, and integral values
// must not pass through float64 when crossing the process boundary.
func DecodeJSON(r io.Reader) (any, error) {
	return decodeJSON(r, false)
}

func decodeJSON(r io.Reader, workflow bool) (any, error) {
	d := json.NewDecoder(r)
	d.UseNumber()
	v, err := readValue(d, workflow)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("expected one JSON value")
	}
	return v, nil
}

func readValue(d *json.Decoder, workflow bool) (any, error) {
	token, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch v := token.(type) {
	case json.Delim:
		switch v {
		case '{':
			obj := &Object{}
			for d.More() {
				k, err := d.Token()
				if err != nil {
					return nil, err
				}
				key := k.(string) // Decoder requires an object key here.
				if obj.Has(key) {
					return nil, errors.New("duplicate JSON key")
				}
				value, err := readValue(d, workflow)
				if err != nil {
					return nil, err
				}
				obj.Set(key, value)
			}
			_, err := d.Token()
			return obj, err
		case '[':
			var items []any
			for d.More() {
				item, err := readValue(d, workflow)
				if err != nil {
					return nil, err
				}
				items = append(items, item)
			}
			_, err := d.Token()
			return items, err
		}
		return nil, errors.New("unexpected JSON delimiter")
	case json.Number:
		if strings.ContainsAny(string(v), ".eE") {
			n, err := v.Float64()
			// HttpCallOperator rewrites JSON as YAML. Java prints these
			// doubles with a leading zero, which YamlTagResolver treats
			// as text. Smaller nonzero magnitudes use scientific notation.
			if workflow && err == nil && -1 < n && n < 1 && (n == 0 || n <= -0.001 || n >= 0.001) {
				if n == 0 {
					return strconv.FormatFloat(n, 'f', 1, 64), nil
				}
				return strconv.FormatFloat(n, 'f', -1, 64), nil
			}
			return n, err
		}
		if n, err := v.Int64(); workflow || err == nil {
			return n, err
		}
	}
	return token, nil
}
