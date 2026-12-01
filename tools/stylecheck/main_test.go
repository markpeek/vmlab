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

// fixAll type-checks src and applies both rules until nothing changes, as
// -fix does, returning the result and the first pass's problems.
func fixAll(t *testing.T, src string) (string, []string) {
	t.Helper()
	return fixPackage(t, "vmlab/x", src)
}

// fixPackage is fixAll for a package with the given import path.
func fixPackage(t *testing.T, path, src string) (string, []string) {
	t.Helper()
	var first []string
	for pass := range 10 {
		fset := token.NewFileSet()
		file, e := parser.ParseFile(fset, "x.go", src, parser.ParseComments)
		if e != nil {
			t.Fatal(e)
		}
		info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
		if _, e = (&types.Config{}).Check(path, fset, []*ast.File{file}, info); e != nil {
			t.Fatal(e)
		}
		p1, e1 := checkSwitches(fset, file, info, []byte(src))
		p2, e2 := checkLiterals(fset, file, info, []byte(src))
		p3, e3 := checkFieldOrder(fset, file, info, []byte(src))
		if pass == 0 {
			first = append(append(p1, p2...), p3...)
		}
		edits := append(append(e1, e2...), e3...)
		if len(edits) == 0 {
			return src, first
		}
		out, e := applyEdits([]byte(src), edits)
		if e != nil {
			t.Fatal(e)
		}
		src = string(out)
	}
	t.Fatal("still changing after ten passes")
	return "", nil
}

func TestSplitsPackedStructLiterals(t *testing.T) {
	src := `package x

type P struct{ A, B, C int }
type T struct {
	X, Y int
	P    *P
}

var short = P{A: 1, B: 2}
var rows = []P{{1, 2, 3}}
var m = map[string]int{"a": 1, "b": 2, "c": 3}
var packed = T{X: 1, Y: 2, P: &P{A: 1, B: 2, C: 3}}
`
	want := `package x

type P struct{ A, B, C int }
type T struct {
	X, Y int
	P    *P
}

var short = P{A: 1, B: 2}
var rows = []P{{1, 2, 3}}
var m = map[string]int{"a": 1, "b": 2, "c": 3}
var packed = T{
	X: 1,
	Y: 2,
	P: &P{
		A: 1,
		B: 2,
		C: 3,
	},
}
`
	got, problems := fixAll(t, src)
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if len(problems) != 2 {
		t.Fatalf("problems %q", problems)
	}
}

func TestReportsButKeepsLiteralsWithComments(t *testing.T) {
	src := `package x

type P struct{ A, B, C int }

var p = P{A: 1, B: 2, /* why */ C: 3}
`
	got, problems := fixAll(t, src)
	if got != src || len(problems) != 1 {
		t.Fatalf("problems %q\n%s", problems, got)
	}
}

func TestOrdersFieldsAsDeclared(t *testing.T) {
	src := `package x

type P struct{ A, B, C int }

var short = P{B: 2, A: 1}
var long = P{
	C: 3,
	A: 1,
	B: 2,
}
var anonymous = struct{ Z, Y int }{Y: 1, Z: 2}
`
	want := `package x

type P struct{ A, B, C int }

var short = P{A: 1, B: 2}
var long = P{
	A: 1,
	B: 2,
	C: 3,
}
var anonymous = struct{ Z, Y int }{Z: 2, Y: 1}
`
	got, problems := fixAll(t, src)
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if len(problems) != 3 {
		t.Fatalf("problems %q", problems)
	}
	// Types from outside the module keep the order their literals use.
	other := "package x\n\ntype P struct{ A, B int }\n\nvar p = P{B: 2, A: 1}\n"
	if got, problems := fixPackage(t, "example.com/x", other); got != other || len(problems) != 0 {
		t.Fatalf("reordered another module's type: %q\n%s", problems, got)
	}
}

func TestFixesALiteralThatBreaksBothRules(t *testing.T) {
	src := "package x\n\ntype P struct{ A, B, C int }\n\nvar p = P{C: 3, A: 1, B: 2}\n"
	want := "package x\n\ntype P struct{ A, B, C int }\n\nvar p = P{\n\tA: 1,\n\tB: 2,\n\tC: 3,\n}\n"
	if got, _ := fixAll(t, src); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
