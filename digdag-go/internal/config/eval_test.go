package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Use the same real input/output pairs as ConfigEvalEngineTest, including
// a calendar day vs an elapsed hour across the spring DST transition.
func TestJavaExpressionFixtures(t *testing.T) {
	load := func(name string) *Object {
		t.Helper()
		value, err := LoadFile(filepath.Join("../../../digdag-core/src/test/resources/io/digdag/core/agent/eval", name+".dig"))
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	for _, tc := range []struct{ name, zone, suffix string }{
		{"basic", "UTC", ""}, {"literal", "UTC", ""}, {"template", "UTC", ""},
		{"moment", "UTC", ""}, {"moment", "Asia/Tokyo", "_jst"}, {"moment", "America/Los_Angeles", "_pst_pdt"},
	} {
		t.Run(tc.name+tc.suffix, func(t *testing.T) {
			zone, err := time.LoadLocation(tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			previous := time.Local
			time.Local = zone
			defer func() { time.Local = previous }()
			params := &Object{}
			params.Set("timezone", tc.zone)
			actual, err := Evaluate(t.Context(), load(tc.name), params, false)
			if err != nil {
				t.Fatal(err)
			}
			want, err := JSON(load(tc.name + "_expected" + tc.suffix))
			if err != nil {
				t.Fatal(err)
			}
			if got, err := JSON(actual); err != nil || got != want {
				t.Fatalf("got %s (%v), want %s", got, err, want)
			}
		})
	}
}

func TestExpressionIsolationAndErrors(t *testing.T) {
	params := &Object{}
	params.Set("token", "PRIVATE_VALUE")
	input := &Object{}
	input.Set("mutate", `${(Object.prototype.leaked = 42, 1)}`)
	input.Set("next", `${typeof leaked}:${token.missing}:${typeof missing}`)
	got, err := Evaluate(t.Context(), input, params, true)
	if err != nil || got.Get("next") != "undefined::undefined" {
		t.Fatalf("unexpected scope: %v (%v)", got, err)
	}
	for _, tc := range []struct{ code, want string }{
		{`${no_such_var}`, "ReferenceError: no_such_var"},
		{`${token.missing.invalid_access}`, "TypeError"},
		{`${1 + }`, "SyntaxError"},
		{`${(function(){throw new Error(token)})()}`, "JavaScript error"},
	} {
		input := &Object{}
		input.Set("expr", tc.code)
		_, err := Evaluate(t.Context(), input, params, true)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "PRIVATE_VALUE") {
			t.Fatalf("%s: expected a redacted %s, got %v", tc.code, tc.want, err)
		}
	}
}
