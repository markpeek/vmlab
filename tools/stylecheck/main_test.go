package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"testing"
)

// fixSwitches type-checks src, a whole file, and returns it with its
// switches sorted, and the problems reported.
func fixSwitches(t *testing.T, src string) (string, []string) {
	t.Helper()
	fset := token.NewFileSet()
	file, e := parser.ParseFile(fset, "x.go", src, parser.ParseComments)
	if e != nil {
		t.Fatal(e)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	if _, e = (&types.Config{}).Check("x", fset, []*ast.File{file}, info); e != nil {
		t.Fatal(e)
	}
	problems, edits := checkSwitches(fset, file, info, []byte(src))
	out := []byte(src)
	slices.SortFunc(edits, func(a, b edit) int { return b.start - a.start })
	for _, ed := range edits {
		out = append(out[:ed.start:ed.start], append([]byte(ed.text), out[ed.end:]...)...)
	}
	return string(out), problems
}

func TestSortsConstantSwitches(t *testing.T) {
	src := `package x

const b = "b"

func f(s string) int {
	switch s {
	// c is third.
	case "c":
		return 3
	default:
		return 0
	case b, "a":
		return 1
	}
}
`
	want := `package x

const b = "b"

func f(s string) int {
	switch s {
	case "a", b:
		return 1
	// c is third.
	case "c":
		return 3
	default:
		return 0
	}
}
`
	got, problems := fixSwitches(t, src)
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if len(problems) != 2 {
		t.Fatalf("problems %q", problems)
	}
	if again, problems := fixSwitches(t, got); again != got || len(problems) != 0 {
		t.Fatalf("sorted switch changed again: %q", problems)
	}
}

func TestLeavesOrderDependentSwitches(t *testing.T) {
	src := `package x

func f(s string, n int, v string) int {
	switch s {
	case v:
		return 1
	case "a":
		return 2
	}
	switch {
	case n > 2:
		return 3
	case n > 1:
		return 4
	}
	switch n {
	case 2:
		fallthrough
	case 1:
		return 5
	}
	return 0
}
`
	got, problems := fixSwitches(t, src)
	if got != src || len(problems) != 0 {
		t.Fatalf("changed an order-dependent switch: %q\n%s", problems, got)
	}
}
