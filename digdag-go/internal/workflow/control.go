package workflow

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// Control operators return unevaluated task definitions, just like a Python
// producer. Only the chosen subtree is evaluated, in its own task scopes.
func Conditional(params *config.Object) (*config.Object, error) {
	yes, err := params.Nested("_do")
	if err != nil {
		return nil, err
	}
	no, err := params.Nested("_else_do")
	if err != nil {
		return nil, err
	}
	if (yes == nil || len(yes.Fields) == 0) && (no == nil || len(no.Fields) == 0) {
		return nil, errors.New("both _do and _else_do are not specified")
	}
	condition := params.Get("_command")
	if n, ok := condition.(int64); ok {
		condition = n != 0
	}
	// A missing ${...} becomes an empty string. Java reads that as false.
	if condition == nil || condition == "" {
		condition = false
	}
	choose, err := boolean(condition)
	if err != nil {
		return nil, fmt.Errorf("if>: %w", err)
	}
	if choose {
		return yes, nil
	}
	return no, nil
}

// for_each> accepts either native values or JSON strings (e.g. a list
// produced by ${...}). Decode only at the map and list boundaries.
func decoded(value any) (any, error) {
	if text, ok := value.(string); ok {
		return config.DecodeJSON(strings.NewReader(text))
	}
	return value, nil
}

type iterations struct {
	body, base, generated *config.Object
}

func newIterations(op string, params *config.Object) (iterations, error) {
	body, err := params.Nested("_do")
	if err != nil || body == nil {
		return iterations{}, fmt.Errorf("%s> requires a _do mapping", op)
	}
	base, err := taskExport(body)
	if err != nil {
		return iterations{}, err
	}
	generated := &config.Object{}
	if params.Has("_parallel") {
		value := params.Get("_parallel")
		enabled, _, err := parallelism(value)
		if err != nil {
			return iterations{}, err
		}
		if enabled {
			generated.Set("_parallel", value)
		}
	}
	return iterations{body, base, generated}, nil
}

func (it iterations) add(name string, vars *config.Object) {
	task := config.Merge(it.body)
	task.Set("_export", vars)
	it.generated.Set(name, task)
}

// Expressions produce strings even when the corresponding YAML literal is numeric.
func integer(v any, bits int) (int64, error) {
	switch n := v.(type) {
	case int64:
		if bits == 64 || int64(int32(n)) == n {
			return n, nil
		}
	case string:
		if i, err := strconv.ParseInt(strings.TrimSpace(n), 10, bits); err == nil {
			return i, nil
		}
	}
	return 0, errors.New("expected an integer")
}

func Loop(params *config.Object, limit int) (*config.Object, error) {
	it, err := newIterations("loop", params)
	if err != nil {
		return nil, err
	}
	count, err := integer(params.Get("_command"), 32)
	if err == nil && params.Has("count") {
		count, err = integer(params.Get("count"), 32)
	}
	if err != nil {
		return nil, fmt.Errorf("loop>: %w", err)
	}
	if count > int64(limit) {
		return nil, fmt.Errorf("Too many loop subtasks. Limit: %d", limit)
	}
	for i := range count {
		vars := config.Merge(it.base)
		vars.Set("i", i)
		it.add("+loop-"+strconv.FormatInt(i, 10), vars)
	}
	return it.generated, nil
}

func ForRange(params *config.Object, limit int) (*config.Object, error) {
	it, err := newIterations("for_range", params)
	if err != nil {
		return nil, err
	}
	raw, err := decoded(params.Get("_command"))
	spec, ok := raw.(*config.Object)
	if err != nil || !ok {
		return nil, errors.New("for_range> expects a range mapping")
	}
	from, err := integer(spec.Get("from"), 64)
	if err != nil {
		return nil, fmt.Errorf("for_range> from: %w", err)
	}
	to, err := integer(spec.Get("to"), 64)
	if err != nil {
		return nil, fmt.Errorf("for_range> to: %w", err)
	}
	if spec.Has("step") == spec.Has("slices") {
		return nil, errors.New("for_range> requires exactly one of step or slices")
	}
	key := "step"
	if spec.Has("slices") {
		key = "slices"
	}
	n, err := integer(spec.Get(key), 64)
	if err != nil || n <= 0 {
		return nil, fmt.Errorf("for_range> %s must be a positive integer", key)
	}
	if from >= to {
		return it.generated, nil
	}
	// A signed pair can span more than MaxInt64. Count before allocating,
	// and advance by the clipped width so the final endpoint never wraps.
	span, width := uint64(to)-uint64(from), uint64(n)
	if key == "slices" {
		width = 1 + (span-1)/width
	}
	count := 1 + (span-1)/width
	if count > uint64(limit) {
		return nil, fmt.Errorf("Too many for_range subtasks (%d). Limit: %d", count, limit)
	}
	for i := range int64(count) {
		end := int64(uint64(from) + min(width, uint64(to)-uint64(from)))
		part := &config.Object{}
		part.Set("from", from)
		part.Set("to", end)
		part.Set("index", i)
		vars := config.Merge(it.base)
		vars.Set("range", part)
		it.add(fmt.Sprintf("+range-from=%d&to=%d", from, end), vars)
		from = end
	}
	return it.generated, nil
}

func ForEach(params *config.Object, limit int) (*config.Object, error) {
	it, err := newIterations("for_each", params)
	if err != nil {
		return nil, err
	}
	raw, err := decoded(params.Get("_command"))
	variables, ok := raw.(*config.Object)
	if err != nil || !ok {
		return nil, errors.New("for_each> expects a mapping of lists")
	}

	// Count before materializing, then enumerate with the last key changing
	// fastest. Indices keep repeated values distinct in the resume journal.
	type axis struct {
		key, tag string
		items    []any
	}
	var axes []axis
	count := 0
	for i, field := range variables.Fields {
		// Axis values can come from data, not just a workflow definition.
		// Never promote one into a hook or retry policy via the loop export.
		switch field.Key {
		case "_check", "_error", "_retry":
			return nil, fmt.Errorf("unsupported execution parameter %q", field.Key)
		}
		v, err := decoded(field.Value)
		items, ok := v.([]any)
		if err != nil || !ok {
			return nil, fmt.Errorf("for_each> expects a list for %q", field.Key)
		}
		if len(items) == 0 {
			// Java seeds a new product on the next nonempty axis.
			axes, count = nil, 0
			continue
		}
		if count == 0 {
			count = 1
		}
		if count > limit/len(items) {
			return nil, fmt.Errorf("Too many for_each subtasks. Limit: %d", limit)
		}
		count *= len(items)
		axes = append(axes, axis{field.Key, fmt.Sprintf("%d=%s", i, nameTag(field.Key)), items})
	}
	for i := range count {
		vars := config.Merge(it.base)
		var name strings.Builder
		name.WriteString("+for-")
		stride := count
		for j, a := range axes {
			stride /= len(a.items)
			index := i / stride % len(a.items)
			value := a.items[index]
			vars.Set(a.key, value)
			text, ok := value.(string)
			if !ok {
				text, err = config.JSON(value)
				if err != nil {
					return nil, err
				}
			}
			if j != 0 {
				name.WriteByte('&')
			}
			fmt.Fprintf(&name, "%s=%d=%s", a.tag, index, nameTag(text))
		}
		it.add(name.String(), vars)
	}
	return it.generated, nil
}

var tagEscapes = strings.NewReplacer("+", "%20", "~", "%7E", "%2A", "*")

// ForEachOperatorFactory truncates at eight UTF-16 units before applying
// Java form encoding, with %20 instead of the task separator '+'.
func nameTag(s string) string {
	units := 0
	for i, r := range s {
		if units == 8 {
			s = s[:i]
			break
		}
		if r > 0xffff {
			if units == 7 {
				s = s[:i] + "?"
				break
			}
			units++
		}
		units++
	}
	return tagEscapes.Replace(url.QueryEscape(s))
}
