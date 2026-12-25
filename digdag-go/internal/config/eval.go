package config

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja/parser"
)

// Copies of digdag-core/src/main/resources/io/digdag/core/agent/{digdag.js,moment.min.js}
// (Moment 2.21.0). Keep the executable independent of the Java checkout.
//
//go:embed digdag.js
var templateJS string

//go:embed moment.min.js
var momentJS string

var library = sync.OnceValues(func() (*goja.Program, error) {
	return goja.Compile("digdag.js", templateJS+"\n"+momentJS, false)
})

type evaluator struct {
	ctx      context.Context
	params   *Object
	extended bool
}

// Evaluate runs after resume selection. The outer scope excludes task-local
// settings. Within each object, only earlier siblings have been evaluated.
func Evaluate(ctx context.Context, input, params *Object, extended bool) (*Object, error) {
	return evaluator{ctx, params, extended}.object(input)
}

func (e evaluator) object(input *Object) (*Object, error) {
	built := &Object{}
	for _, field := range input.Fields {
		if field.Key != "_do" && field.Key != "_else_do" {
			v, err := e.value(field.Value, built)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", field.Key, err)
			}
			field.Value = v
		}
		built.put(field)
	}
	return built, nil
}

func (e evaluator) value(input any, local *Object) (any, error) {
	switch v := input.(type) {
	case *Object:
		return e.object(v)
	case []any:
		items := make([]any, len(v))
		for i, item := range v {
			x, err := e.value(item, local)
			if err != nil {
				return nil, err
			}
			items[i] = x
		}
		return items, nil
	case string:
		if !strings.Contains(v, "${") {
			return strings.ReplaceAll(v, "$$", "$"), nil
		}
		// Local keys shadow whole objects here, unlike input-layer merges.
		scope := Merge(e.params)
		for _, f := range local.Fields {
			scope.put(f)
		}
		params, err := JSON(scope)
		if err != nil {
			return nil, err
		}
		return render(e.ctx, v, params, e.extended)
	default:
		return input, nil
	}
}

func render(ctx context.Context, code, params string, extended bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	program, err := library()
	if err != nil {
		return "", err
	}
	// A fresh context per template prevents mutations of globals/prototypes
	// from escaping into another field. Pass JSON, never host objects.
	vm := goja.New()
	vm.SetParserOptions(parser.WithDisableSourceMaps)
	vm.SetMaxCallStackSize(1024)
	if _, err := vm.RunProgram(program); err != nil {
		return "", err
	}
	template, ok := goja.AssertFunction(vm.Get("template"))
	if !ok {
		return "", errors.New("missing Digdag template function")
	}
	timeout, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	stop := context.AfterFunc(timeout, func() { vm.Interrupt(timeout.Err()) })
	defer stop()
	result, err := template(goja.Undefined(), vm.ToValue(code), vm.ToValue(params), vm.ToValue(extended))
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", templateError(vm, err, code)
	}
	return result.String(), nil
}

var missingName = regexp.MustCompile(`^([a-zA-Z_$][a-zA-Z0-9_$]*) is not defined$`)

// MissingVariable identifies a simple ${name} reference without retaining
// any surrounding command text or JavaScript in an error.
type MissingVariable string

func (name MissingVariable) Error() string {
	return "failed to evaluate expression (ReferenceError: " + string(name) + " is not defined)"
}

// Exception messages and generated source can include parameter values. Keep
// the failure category and a missing identifier, not the script or payload.
func templateError(vm *goja.Runtime, err error, code string) error {
	var interrupted *goja.InterruptedError
	if errors.As(err, &interrupted) {
		return errors.New("JavaScript evaluation timed out")
	}
	category := "JavaScript error"
	var missing MissingVariable
	var exception *goja.Exception
	if errors.As(err, &exception) {
		vm.Try(func() {
			obj, ok := exception.Value().(*goja.Object)
			if !ok {
				return
			}
			if name := obj.Get("name"); name != nil {
				switch n := name.String(); n {
				case "ReferenceError", "SyntaxError", "TypeError", "RangeError":
					category = n
				}
			}
			if msg := obj.Get("message"); category == "ReferenceError" && msg != nil {
				if m := missingName.FindStringSubmatch(msg.String()); m != nil && strings.Contains(code, m[1]) {
					if strings.Contains(code, "${"+m[1]+"}") {
						missing = MissingVariable(m[1])
					} else {
						category += ": " + m[0]
					}
				}
			}
		})
	}
	if missing != "" {
		return missing
	}
	return fmt.Errorf("failed to evaluate expression (%s)", category)
}
