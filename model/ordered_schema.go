package model

import (
	"bytes"
	"encoding/json"
	"reflect"
	"sort"
)

// orderedToolParameters keeps schema JSON stable while allowing the intent
// property to remain the first advertised input field.
type orderedToolParameters struct {
	schema map[string]any
}

// OrderedToolParameters wraps a tool schema with deterministic JSON
// marshalling. The returned value is intentionally typed as any so callers can
// keep their existing schema map representations.
func OrderedToolParameters(schema map[string]any) any {
	return orderedToolParameters{schema: schema}
}

func (s orderedToolParameters) MarshalJSON() ([]byte, error) {
	return marshalSchemaObject(s.schema)
}

func marshalSchemaObject(schema map[string]any) ([]byte, error) {
	preferred := []string{"type", "properties", "required", "additionalProperties"}
	return marshalObject(schema, preferred, true)
}

func marshalObject(values map[string]any, preferred []string, intentFirst bool) ([]byte, error) {
	if values == nil {
		return []byte("{}"), nil
	}
	keys := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, key := range preferred {
		if _, ok := values[key]; ok {
			keys = append(keys, key)
			seen[key] = struct{}{}
		}
	}
	remaining := make([]string, 0, len(values)-len(keys))
	for key := range values {
		if _, ok := seen[key]; !ok {
			remaining = append(remaining, key)
		}
	}
	sort.Strings(remaining)
	keys = append(keys, remaining...)

	var out bytes.Buffer
	out.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			out.WriteByte(',')
		}
		encodedKey, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		out.Write(encodedKey)
		out.WriteByte(':')
		value := values[key]
		encodedValue, err := marshalOrderedValue(value, intentFirst && key == "properties")
		if err != nil {
			return nil, err
		}
		out.Write(encodedValue)
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

func marshalOrderedValue(value any, intentFirst bool) ([]byte, error) {
	if value == nil {
		return []byte("null"), nil
	}
	switch typed := value.(type) {
	case map[string]any:
		preferred := []string(nil)
		if intentFirst {
			preferred = []string{"intent"}
		}
		return marshalObject(typed, preferred, false)
	case []any:
		return marshalOrderedSlice(reflect.ValueOf(typed))
	}

	// Handle typed maps and slices as well, so nested schema values remain
	// deterministic when callers use aliases such as map[string]string.
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Map:
		if rv.IsNil() {
			return []byte("null"), nil
		}
		if rv.Type().Key().Kind() != reflect.String {
			return json.Marshal(value)
		}
		keys := rv.MapKeys()
		sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
		values := make(map[string]any, len(keys))
		for _, key := range keys {
			values[key.String()] = rv.MapIndex(key).Interface()
		}
		preferred := []string(nil)
		if intentFirst {
			preferred = []string{"intent"}
		}
		return marshalObject(values, preferred, false)
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return []byte("null"), nil
		}
		return marshalOrderedSlice(rv)
	default:
		return json.Marshal(value)
	}
}

func marshalOrderedSlice(values reflect.Value) ([]byte, error) {
	var out bytes.Buffer
	out.WriteByte('[')
	for i := 0; i < values.Len(); i++ {
		if i > 0 {
			out.WriteByte(',')
		}
		encoded, err := marshalOrderedValue(values.Index(i).Interface(), false)
		if err != nil {
			return nil, err
		}
		out.Write(encoded)
	}
	out.WriteByte(']')
	return out.Bytes(), nil
}
