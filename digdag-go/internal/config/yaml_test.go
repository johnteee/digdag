package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestYAMLMergeOrder(t *testing.T) {
	const input = `key: &key x
base: &base {*key : old, a: 1, nested: {lose: true}}
second: &second {x: other, b: 2}
sources: &sources [*base, *second]
before: {x: early, z: 0, <<: *sources, nested: {win: true}}
after: &after {p: first, <<: [*second, *base], x: late, q: last}
copy: {<<: *after}
inline: {<<: {<<: *base, x: ignored, added: 3}}
literal: {"<<": *key}
explicit: {!!merge "<<": {z: ok}}
again: &key other
last: *key
`
	obj, err := LoadWorkflowSource(strings.NewReader(input), "params.yml", false)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"before":   `{"x":"early","z":0,"a":1,"nested":{"win":true},"b":2}`,
		"after":    `{"p":"first","x":"late","b":2,"a":1,"nested":{"lose":true},"q":"last"}`,
		"copy":     `{"p":"first","x":"late","b":2,"a":1,"nested":{"lose":true},"q":"last"}`,
		"inline":   `{"x":"old","a":1,"nested":{"lose":true},"added":3}`,
		"literal":  `{"<<":"x"}`,
		"explicit": `{"z":"ok"}`,
		"last":     `"other"`,
	} {
		if got, err := JSON(obj.Get(key)); err != nil || got != want {
			t.Errorf("%s: got %s (%v), want %s", key, got, err, want)
		}
	}
}

func TestYAMLMergeBeforeInclude(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "add.yml"), []byte("nested: {a: file, keep: ok}\ninsert: added\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const input = `path: &file add.yml
base: &base
  nested: {a: original}
  !include : *file
  other: end
child:
  <<: *base
  nested: {b: override}
skip: {<<: {unused: {!include : missing.yml}}, unused: ok}
repeated:
  &directive !include : missing.yml
  before: first
  *directive : *file
`
	obj, err := LoadWorkflowSource(strings.NewReader(input), filepath.Join(dir, "job.dig"), false)
	if err != nil {
		t.Fatal(err)
	}
	// The winning nested key stays *before* the include. Merging an already
	// loaded Object instead would discard both a and keep.
	if got, err := JSON(obj.Get("child")); err != nil || got != `{"nested":{"b":"override","a":"file","keep":"ok"},"insert":"added","other":"end"}` {
		t.Fatalf("merged include: %s (%v)", got, err)
	}
	if got, err := JSON(obj.Get("repeated")); err != nil || got != `{"before":"first","nested":{"a":"file","keep":"ok"},"insert":"added"}` {
		t.Fatalf("aliased include key: %s (%v)", got, err)
	}
}

func TestYAMLAliasSiblingIncludes(t *testing.T) {
	dir := t.TempDir()
	text := strings.Repeat("x", 16<<10)
	// Each copy expands to just over 10 MiB. The parent has no aliases.
	body := "text: &v " + text + "\nitems: [" + strings.Repeat("*v, ", 640) + "]\n"
	if err := os.WriteFile(filepath.Join(dir, "big.yml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "input.yml")
	const pair = "a: {!include : big.yml}\nb: {!include : big.yml}\n"
	if _, err := LoadWorkflowSource(strings.NewReader(pair), path, false); err == nil || !strings.Contains(err.Error(), "YAML alias expansion limit") {
		t.Errorf("expected combined expansion to exceed the limit, got %v", err)
	}
	obj, err := LoadWorkflowSource(strings.NewReader("!include : big.yml\n"), path, false)
	if err != nil {
		t.Fatal(err)
	}
	if items, ok := obj.Get("items").([]any); !ok || len(items) != 640 || items[639] != text {
		t.Fatal("a single include in a new load did not expand correctly")
	}
}

func TestYAMLAliasLimits(t *testing.T) {
	var chain strings.Builder
	chain.WriteString("root: &n0 value\n")
	for i := 1; i <= 64; i++ {
		fmt.Fprintf(&chain, "key%d: &n%d [*n%d]\n", i, i, i-1)
	}
	obj, err := LoadWorkflowSource(strings.NewReader(chain.String()), "chain.yml", false)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := JSON(obj.Get("key64")); err != nil || got != strings.Repeat("[", 64)+`"value"`+strings.Repeat("]", 64) {
		t.Fatalf("alias chain: %s (%v)", got, err)
	}
	dir := t.TempDir()
	large := "text: &text " + strings.Repeat("x", 1024) + "\nitems: [" + strings.Repeat("*text, ", 128) + "]\n"
	if err := os.WriteFile(filepath.Join(dir, "large.yml"), []byte(large), 0600); err != nil {
		t.Fatal(err)
	}
	for name, input := range map[string]string{
		"deep":         chain.String() + "too: [*n64]\n",
		"large scalar": "value: &v " + strings.Repeat("x", 64<<10) + "\nitems: [" + strings.Repeat("*v, ", 256) + "]\n",
		"includes":     "base: &v {!include : large.yml}\nitems: [" + strings.Repeat("*v, ", 128) + "]\n",
		"wide": `a: &a [1,2,3,4,5,6,7,8,9,10]
b: &b [*a,*a,*a,*a,*a,*a,*a,*a,*a,*a]
c: &c [*b,*b,*b,*b,*b,*b,*b,*b,*b,*b]
d: &d [*c,*c,*c,*c,*c,*c,*c,*c,*c,*c]
e: &e [*d,*d,*d,*d,*d,*d,*d,*d,*d,*d]
f: [*e,*e,*e]`,
	} {
		if _, err := LoadWorkflowSource(strings.NewReader(input), filepath.Join(dir, "input.yml"), false); err == nil || !strings.Contains(err.Error(), "YAML alias expansion limit") {
			t.Errorf("%s: expected an expansion limit error, got %v", name, err)
		}
	}
}
