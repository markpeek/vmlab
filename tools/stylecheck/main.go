// Command stylecheck enforces vmlab's Go style rules that gofmt and the
// linters don't:
//
//   - switch: a value switch whose cases are all constants, with no
//     fallthrough, lists its cases, and the values within each case, in
//     alphabetical order, with default last. Only such switches can be
//     reordered without changing what they do.
//   - literal: a keyed struct literal with three or more fields puts each
//     field on its own line.
//   - order: a keyed literal of a struct type defined in this module lists
//     its fields in the order the type declares them.
//   - name: error variables are named err, and a one-letter local name's
//     scope spans at most shortNameLines lines, except for receivers, a
//     local sharing its type's receiver name, testing parameters, w and r
//     for writers and readers, p for a Read or Write buffer, and integer
//     loop indexes i and j.
//
// It loads the module's packages, tests included, for FreeBSD and Linux
// without cgo and with the lab build tag. Files only those builds leave
// out, such as cgo files and *_other.go, aren't checked. With -fix it
// rewrites the files instead of reporting, then reports what it couldn't
// fix, such as literals with comments inside and cases split over lines.
//
// Usage, from the repository root:
//
//	go -C tools run ./stylecheck [-fix] ..
package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

// edit replaces src[start:end] of a file.
type edit struct {
	start, end int
	text       string
}

func main() {
	fix := flag.Bool("fix", false, "rewrite files instead of reporting")
	flag.BoolVar(&checkTests, "tests", true, "also check _test.go files")
	flag.Parse()
	root := "."
	if flag.NArg() > 0 {
		root = flag.Arg(0)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		fail(err)
	}
	if !*fix {
		os.Exit(run(root, false))
	}
	// Each pass makes only the outermost of nested edits, so fix again until
	// nothing is left.
	for range 10 {
		if run(root, true) == 0 {
			os.Exit(run(root, false))
		}
	}
	fail(fmt.Errorf("problems left after ten passes"))
}

// checkTests includes _test.go files.
var checkTests bool

// run checks the module under root, and returns how many problems it found
// (with fix, how many files it rewrote).
func run(root string, fix bool) int {
	problems := map[string][]string{}
	edits := map[string][]edit{}
	seen := map[string]bool{}
	for _, goos := range []string{"freebsd", "linux"} {
		cfg := &packages.Config{
			Mode:       packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
			Dir:        root,
			Tests:      true,
			BuildFlags: []string{"-tags=lab"},
			Env:        append(os.Environ(), "GOOS="+goos, "GOARCH=amd64", "CGO_ENABLED=0"),
		}
		pkgs, err := packages.Load(cfg, "./...")
		if err != nil {
			fail(err)
		}
		if packages.PrintErrors(pkgs) > 0 {
			os.Exit(1)
		}
		for _, pkg := range pkgs {
			for _, file := range pkg.Syntax {
				name := pkg.Fset.File(file.Pos()).Name()
				if seen[name] || !checkTests && strings.HasSuffix(name, "_test.go") {
					continue
				}
				seen[name] = true
				src, err := os.ReadFile(name)
				if err != nil {
					fail(err)
				}
				p, ed := checkSwitches(pkg.Fset, file, pkg.TypesInfo, src)
				problems[name] = append(problems[name], p...)
				edits[name] = append(edits[name], ed...)
				p, ed = checkLiterals(pkg.Fset, file, pkg.TypesInfo, src)
				problems[name] = append(problems[name], p...)
				edits[name] = append(edits[name], ed...)
				p, ed = checkFieldOrder(pkg.Fset, file, pkg.TypesInfo, src)
				problems[name] = append(problems[name], p...)
				edits[name] = append(edits[name], ed...)
				problems[name] = append(problems[name], checkNames(pkg.Fset, file, pkg.TypesInfo)...)
			}
		}
	}
	files := make([]string, 0, len(problems))
	for name := range problems {
		files = append(files, name)
	}
	sort.Strings(files)
	count := 0
	for _, name := range files {
		if fix {
			if len(edits[name]) > 0 {
				if err := apply(name, edits[name]); err != nil {
					fail(err)
				}
				count++
			}
			continue
		}
		rel, _ := filepath.Rel(root, name)
		for _, p := range problems[name] {
			fmt.Printf("%s:%s\n", rel, p)
			count++
		}
	}
	if count > 0 && !fix {
		fmt.Fprintf(os.Stderr, "stylecheck: %d problems; run go -C tools run ./stylecheck -fix ..\n", count)
		return 1
	}
	return count
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "stylecheck:", err)
	os.Exit(2)
}

// apply makes edits to a file, then formats it. An edit inside another is
// left for the next pass: the outer one was computed from the original text.
func apply(name string, edits []edit) error {
	src, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	out, err := applyEdits(src, edits)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return os.WriteFile(name, out, 0644)
}

func applyEdits(src []byte, edits []edit) ([]byte, error) {
	// Of two edits to the same text, as when a literal breaks two rules,
	// the first is made and the other is left for the next pass.
	var outer []edit
	for i, ed := range edits {
		inside := false
		for j, o := range edits {
			same := o.start == ed.start && o.end == ed.end
			if j != i && o.start <= ed.start && ed.end <= o.end && (!same || j < i) {
				inside = true
				break
			}
		}
		if !inside {
			outer = append(outer, ed)
		}
	}
	slices.SortFunc(outer, func(a, b edit) int { return b.start - a.start })
	out := slices.Clone(src)
	for _, ed := range outer {
		out = append(out[:ed.start:ed.start], append([]byte(ed.text), out[ed.end:]...)...)
	}
	return format.Source(out)
}

// checkLiterals reports, and returns the edits that split, keyed struct
// literals of three or more fields that put two fields on a line, or the
// first on the line of the opening brace. A literal with comments inside is
// reported but not rewritten, so no comment is lost.
func checkLiterals(fset *token.FileSet, file *ast.File, info *types.Info, src []byte) ([]string, []edit) {
	var problems []string
	var edits []edit
	offset := func(p token.Pos) int { return fset.Position(p).Offset }
	line := func(p token.Pos) int { return fset.Position(p).Line }
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok || len(lit.Elts) < 3 || !isStruct(info, lit) {
			return true
		}
		for _, el := range lit.Elts {
			if _, keyed := el.(*ast.KeyValueExpr); !keyed {
				return true
			}
		}
		packed := line(lit.Elts[0].Pos()) == line(lit.Lbrace)
		for i := 1; i < len(lit.Elts); i++ {
			packed = packed || line(lit.Elts[i].Pos()) == line(lit.Elts[i-1].End())
		}
		if !packed {
			return true
		}
		problems = append(problems, fmt.Sprintf("%d: put each of the %d fields on its own line", line(lit.Lbrace), len(lit.Elts)))
		for _, cg := range file.Comments {
			if cg.Pos() > lit.Lbrace && cg.End() < lit.Rbrace {
				return true
			}
		}
		var b strings.Builder
		b.WriteString("{\n")
		for _, el := range lit.Elts {
			b.Write(src[offset(el.Pos()):offset(el.End())])
			b.WriteString(",\n")
		}
		b.WriteString("}")
		edits = append(edits, edit{start: offset(lit.Lbrace), end: offset(lit.Rbrace) + 1, text: b.String()})
		return true
	})
	return problems, edits
}

// checkFieldOrder reports, and returns the edits that reorder, keyed
// literals of this module's struct types whose fields aren't in declaration
// order. A literal with comments inside is reported but not rewritten.
func checkFieldOrder(fset *token.FileSet, file *ast.File, info *types.Info, src []byte) ([]string, []edit) {
	var problems []string
	var edits []edit
	offset := func(p token.Pos) int { return fset.Position(p).Offset }
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok || len(lit.Elts) < 2 {
			return true
		}
		st, ok := moduleStruct(info, lit)
		if !ok {
			return true
		}
		index := map[string]int{}
		for i := range st.NumFields() {
			index[st.Field(i).Name()] = i
		}
		order := make([]int, len(lit.Elts))
		for i, el := range lit.Elts {
			kv, ok := el.(*ast.KeyValueExpr)
			if !ok {
				return true
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok {
				return true
			}
			order[i] = index[key.Name]
		}
		if slices.IsSorted(order) {
			return true
		}
		problems = append(problems, fmt.Sprintf("%d: list the fields in the order %s declares them", fset.Position(lit.Lbrace).Line, typeName(info, lit)))
		for _, cg := range file.Comments {
			if cg.Pos() > lit.Lbrace && cg.End() < lit.Rbrace {
				return true
			}
		}
		// Go evaluates the values in the order written, so values with
		// effects that might depend on each other are left for a person.
		effects := 0
		for _, el := range lit.Elts {
			if hasEffects(info, el.(*ast.KeyValueExpr).Value) {
				effects++
			}
		}
		if effects > 1 {
			return true
		}
		elts := slices.Clone(lit.Elts)
		slices.SortStableFunc(elts, func(a, b ast.Expr) int {
			return index[a.(*ast.KeyValueExpr).Key.(*ast.Ident).Name] - index[b.(*ast.KeyValueExpr).Key.(*ast.Ident).Name]
		})
		texts := make([]string, len(elts))
		for i, el := range elts {
			texts[i] = string(src[offset(el.Pos()):offset(el.End())])
		}
		text := "{" + strings.Join(texts, ", ") + "}"
		if fset.Position(lit.Lbrace).Line != fset.Position(lit.Rbrace).Line {
			text = "{\n" + strings.Join(texts, ",\n") + ",\n}"
		}
		edits = append(edits, edit{start: offset(lit.Lbrace), end: offset(lit.Rbrace) + 1, text: text})
		return true
	})
	return problems, edits
}

// hasEffects reports whether evaluating x calls a function or receives
// from a channel. Conversions and builtins such as len don't count.
func hasEffects(info *types.Info, x ast.Expr) bool {
	found := false
	ast.Inspect(x, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			tv, ok := info.Types[n.Fun]
			if !ok || !tv.IsType() && !tv.IsBuiltin() {
				found = true
			}
		case *ast.FuncLit:
			return false
		case *ast.UnaryExpr:
			found = found || n.Op == token.ARROW
		}
		return !found
	})
	return found
}

// moduleStruct returns the struct type lit builds when this module defines
// it: a named type from a vmlab package, or a struct type written out here.
func moduleStruct(info *types.Info, lit *ast.CompositeLit) (*types.Struct, bool) {
	tv, ok := info.Types[lit]
	if !ok {
		return nil, false
	}
	t := tv.Type
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return nil, false
	}
	if named, ok := t.(*types.Named); ok {
		pkg := named.Obj().Pkg()
		if pkg == nil || pkg.Path() != "vmlab" && !strings.HasPrefix(pkg.Path(), "vmlab/") {
			return nil, false
		}
	}
	return st, true
}

func typeName(info *types.Info, lit *ast.CompositeLit) string {
	return types.TypeString(info.Types[lit].Type, func(p *types.Package) string { return p.Name() })
}

// isStruct reports whether lit builds a struct, directly or through a
// pointer, as an element of a slice or map literal with the type elided.
func isStruct(info *types.Info, lit *ast.CompositeLit) bool {
	tv, ok := info.Types[lit]
	if !ok {
		return false
	}
	t := tv.Type.Underlying()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem().Underlying()
	}
	_, ok = t.(*types.Struct)
	return ok
}

// checkSwitches reports, and returns the edits that sort, the reorderable
// switches of a file whose cases are out of order.
func checkSwitches(fset *token.FileSet, file *ast.File, info *types.Info, src []byte) ([]string, []edit) {
	var problems []string
	var edits []edit
	offset := func(p token.Pos) int { return fset.Position(p).Offset }
	ast.Inspect(file, func(n ast.Node) bool {
		s, ok := n.(*ast.SwitchStmt)
		if !ok || s.Tag == nil || !reorderable(s, info) {
			return true
		}
		clauses := make([]*ast.CaseClause, len(s.Body.List))
		for i, st := range s.Body.List {
			clauses[i] = st.(*ast.CaseClause)
		}
		text := func(x ast.Expr) string { return string(src[offset(x.Pos()):offset(x.End())]) }
		// Each clause's chunk runs from the start of its line, or of the
		// comments right above it, to the start of the next chunk.
		starts := make([]int, len(clauses))
		prevEnd := offset(s.Body.Lbrace)
		for i, cc := range clauses {
			starts[i] = lineStart(src, offset(cc.Case))
			for _, cg := range file.Comments {
				c := offset(cg.Pos())
				if c > prevEnd && c < offset(cc.Case) && lineOf(src, c) != lineOf(src, prevEnd) {
					starts[i] = min(starts[i], lineStart(src, c))
				}
			}
			prevEnd = offset(cc.End())
			if len(cc.Body) == 0 {
				prevEnd = offset(cc.Colon)
			}
		}
		end := lineStart(src, offset(s.Body.Rbrace))
		type chunk struct {
			key, text string
			isDefault bool
		}
		chunks := make([]chunk, len(clauses))
		changed := false
		for i, cc := range clauses {
			stop := end
			if i+1 < len(clauses) {
				stop = starts[i+1]
			}
			body := string(src[starts[i]:stop])
			if cc.List == nil {
				chunks[i] = chunk{text: body, isDefault: true}
				continue
			}
			values := make([]string, len(cc.List))
			for j, x := range cc.List {
				values[j] = text(x)
			}
			sorted := slices.Clone(values)
			slices.SortStableFunc(sorted, compare)
			if !slices.Equal(values, sorted) {
				problems = append(problems, fmt.Sprintf("%d: case values not in order: %s", fset.Position(cc.Case).Line, strings.Join(values, ", ")))
				// A case split over lines is reported but left as
				// written, for its line breaks and comments.
				if lineOf(src, offset(cc.Case)) == lineOf(src, offset(cc.Colon)) {
					changed = true
					head := string(src[offset(cc.Case):offset(cc.Colon)])
					body = strings.Replace(body, head, "case "+strings.Join(sorted, ", "), 1)
				}
			}
			chunks[i] = chunk{key: sorted[0], text: body}
		}
		ordered := slices.Clone(chunks)
		slices.SortStableFunc(ordered, func(a, b chunk) int {
			switch {
			case a.isDefault && b.isDefault:
				return 0
			case a.isDefault:
				return 1
			case b.isDefault:
				return -1
			}
			return compare(a.key, b.key)
		})
		for i := range chunks {
			if chunks[i].key != ordered[i].key || chunks[i].isDefault != ordered[i].isDefault {
				changed = true
				problems = append(problems, fmt.Sprintf("%d: switch cases not in alphabetical order", fset.Position(s.Switch).Line))
				break
			}
		}
		if changed {
			var b strings.Builder
			for _, c := range ordered {
				b.WriteString(c.text)
			}
			edits = append(edits, edit{start: starts[0], end: end, text: b.String()})
		}
		return true
	})
	return problems, edits
}

// reorderable reports whether a value switch's cases are all constants and
// none falls through, so their order can't change what it does.
func reorderable(s *ast.SwitchStmt, info *types.Info) bool {
	for _, st := range s.Body.List {
		cc := st.(*ast.CaseClause)
		for _, x := range cc.List {
			if tv, ok := info.Types[x]; !ok || tv.Value == nil {
				return false
			}
		}
		if n := len(cc.Body); n > 0 {
			if b, ok := cc.Body[n-1].(*ast.BranchStmt); ok && b.Tok == token.FALLTHROUGH {
				return false
			}
		}
	}
	return true
}

// compare orders case values alphabetically, ignoring case.
func compare(a, b string) int {
	if c := strings.Compare(strings.ToLower(a), strings.ToLower(b)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

func lineStart(src []byte, off int) int {
	for off > 0 && src[off-1] != '\n' {
		off--
	}
	return off
}

func lineOf(src []byte, off int) int {
	return strings.Count(string(src[:off]), "\n")
}

// shortNameLines is how many lines a one-letter name's scope may span: a
// short name reads well only near its declaration.
var shortNameLines = 15

// checkNames reports error variables named e, which should be err, and
// one-letter local names whose scope spans more than shortNameLines lines.
// Receivers, testing parameters, w and r for writers and readers, and
// integer loop indexes i and j keep their conventional short names.
func checkNames(fset *token.FileSet, file *ast.File, info *types.Info) []string {
	var problems []string
	receivers := map[*ast.Ident]bool{}
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv != nil {
			for _, field := range fd.Recv.List {
				for _, id := range field.Names {
					receivers[id] = true
				}
			}
		}
	}
	for id, obj := range info.Defs {
		v, ok := obj.(*types.Var)
		if !ok || v.IsField() || v.Parent() == nil || v.Pkg() == nil || v.Parent() == v.Pkg().Scope() || receivers[id] || len(id.Name) != 1 || id.Name == "_" {
			continue
		}
		if fset.File(id.Pos()) != fset.File(file.Pos()) {
			continue
		}
		line := fset.Position(id.Pos()).Line
		if id.Name == "e" && types.Implements(v.Type(), errorType) {
			problems = append(problems, fmt.Sprintf("%d: name the error err, not e", line))
			continue
		}
		if conventionalShortName(id.Name, v.Type()) || receiverName(v.Type()) == id.Name {
			continue
		}
		end := v.Parent().End()
		if !end.IsValid() {
			continue
		}
		if span := fset.Position(end).Line - line; span > shortNameLines {
			problems = append(problems, fmt.Sprintf("%d: %s (%s) is used across %d lines; give it a descriptive name", line, id.Name, types.TypeString(v.Type(), shortQualifier), span))
		}
	}
	return problems
}

var errorType = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

// conventionalShortName reports a one-letter name Go code conventionally
// uses whatever its scope.
func conventionalShortName(name string, t types.Type) bool {
	switch name {
	case "b", "f", "t":
		return isNamed(t, "testing", "B", "F", "T", "TB")
	case "i", "j":
		basic, ok := t.Underlying().(*types.Basic)
		return ok && basic.Info()&types.IsInteger != 0
	case "p":
		// The buffer of io.Reader's Read and io.Writer's Write.
		slice, ok := t.(*types.Slice)
		return ok && types.Identical(slice.Elem(), types.Typ[types.Byte])
	case "r":
		return implements(t, "io", "Reader") || implements(t, "io", "ReaderAt")
	case "w":
		return implements(t, "io", "Writer")
	}
	return false
}

// isNamed reports whether t is, or points to, one of pkg's named types.
func isNamed(t types.Type, pkg string, names ...string) bool {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := t.(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == pkg && slices.Contains(names, n.Obj().Name())
}

// implements reports whether t has the methods of pkg's interface name,
// matched by method name so io needn't be imported by the checked package.
func implements(t types.Type, pkg, name string) bool {
	methods := map[string]string{"Reader": "Read", "ReaderAt": "ReadAt", "Writer": "Write"}
	set := types.NewMethodSet(t)
	if _, ok := t.Underlying().(*types.Interface); !ok {
		set = types.NewMethodSet(types.NewPointer(t))
	}
	for i := range set.Len() {
		if set.At(i).Obj().Name() == methods[name] {
			return true
		}
	}
	return false
}

// receiverName is the receiver name t's methods use, such as c for
// *Controller, so a local of that type can share it.
func receiverName(t types.Type) string {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := t.(*types.Named)
	if !ok {
		return ""
	}
	for i := range n.NumMethods() {
		if recv := n.Method(i).Signature().Recv(); recv != nil && recv.Name() != "" && recv.Name() != "_" {
			return recv.Name()
		}
	}
	return ""
}

// shortQualifier writes package-qualified types with the package name only.
func shortQualifier(p *types.Package) string { return p.Name() }
