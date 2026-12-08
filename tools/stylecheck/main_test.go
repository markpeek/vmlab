package main

import (
	"go/ast"
	"go/importer"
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
	file, err := parser.ParseFile(fset, "x.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	if _, err = (&types.Config{}).Check("x", fset, []*ast.File{file}, info); err != nil {
		t.Fatal(err)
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
		file, err := parser.ParseFile(fset, "x.go", src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
		if _, err = (&types.Config{}).Check(path, fset, []*ast.File{file}, info); err != nil {
			t.Fatal(err)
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
		out, err := applyEdits([]byte(src), edits)
		if err != nil {
			t.Fatal(err)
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

// Values are evaluated in the order written, so two with effects keep it.
func TestReportsButKeepsFieldOrderWithEffects(t *testing.T) {
	src := `package x

type P struct{ A, B int }

func next() int { return 1 }

var calls = P{B: next(), A: next()}
var conversions = P{B: int(2), A: len("a")}
`
	want := `package x

type P struct{ A, B int }

func next() int { return 1 }

var calls = P{B: next(), A: next()}
var conversions = P{A: len("a"), B: int(2)}
`
	got, problems := fixAll(t, src)
	if got != want || len(problems) != 2 {
		t.Fatalf("problems %q\n%s", problems, got)
	}
}

// A case split over lines is reported, not rewritten.
func TestReportsSplitCaseValues(t *testing.T) {
	src := `package x

func f(s string) int {
	switch s {
	case "b",
		"a":
		return 1
	}
	return 0
}
`
	got, problems := fixSwitches(t, src)
	if got != src || len(problems) != 1 {
		t.Fatalf("problems %q\n%s", problems, got)
	}
}

func TestFixesALiteralThatBreaksBothRules(t *testing.T) {
	src := "package x\n\ntype P struct{ A, B, C int }\n\nvar p = P{C: 3, A: 1, B: 2}\n"
	want := "package x\n\ntype P struct{ A, B, C int }\n\nvar p = P{\n\tA: 1,\n\tB: 2,\n\tC: 3,\n}\n"
	if got, _ := fixAll(t, src); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestChecksNames(t *testing.T) {
	src := `package x

import (
	"errors"
	"io"
	"testing"
)

type node struct{}

func (n *node) walk() {}

func long(w io.Writer, r io.Reader, p []byte, tb *testing.T) error {
	e := errors.New("x")
	var k int
	n := &node{}
	for i := 0; i < 3; i++ {
		k += i
	}
	_ = k
	_ = n
	_ = w
	_ = r
	_ = p
	_ = tb
	_ = 1
	_ = 2
	_ = 3
	_ = 4
	_ = 5
	_ = 6
	return e
}

func short() {
	s := "fine here"
	_ = s
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "x.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}}
	if _, err = (&types.Config{Importer: importer.Default()}).Check("x", fset, []*ast.File{file}, info); err != nil {
		t.Fatal(err)
	}
	got := checkNames(fset, file, info)
	slices.Sort(got)
	want := []string{
		"14: name the error err, not e",
		"15: k (int) is used across 18 lines; give it a descriptive name",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}
