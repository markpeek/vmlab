// Command stylecheck enforces vmlab's Go style rules that gofmt and the
// linters don't:
//
//   - switch: a value switch whose cases are all constants, with no
//     fallthrough, lists its cases, and the values within each case, in
//     alphabetical order, with default last. Only such switches can be
//     reordered without changing what they do.
//
// It loads the module's packages, tests included, for FreeBSD and Linux and
// with the lab build tag, so every file is checked. With -fix it rewrites
// the files instead of reporting.
//
// Usage, from the repository root:
//
//	go -C tools run ./stylecheck [-fix] ..
package main

import (
	"flag"
	"fmt"
	"go/ast"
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
	flag.Parse()
	root := "."
	if flag.NArg() > 0 {
		root = flag.Arg(0)
	}
	root, e := filepath.Abs(root)
	if e != nil {
		fail(e)
	}
	if !*fix {
		os.Exit(run(root, false))
	}
	// An edit to an outer switch is computed from the file before the edits
	// to switches inside it, and replaces them, so fix again until nothing
	// is left.
	for range 5 {
		if run(root, true) == 0 {
			return
		}
	}
	fail(fmt.Errorf("switches still out of order after five passes"))
}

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
		pkgs, e := packages.Load(cfg, "./...")
		if e != nil {
			fail(e)
		}
		if packages.PrintErrors(pkgs) > 0 {
			os.Exit(1)
		}
		for _, pkg := range pkgs {
			for _, file := range pkg.Syntax {
				name := pkg.Fset.File(file.Pos()).Name()
				if seen[name] {
					continue
				}
				seen[name] = true
				src, e := os.ReadFile(name)
				if e != nil {
					fail(e)
				}
				p, ed := checkSwitches(pkg.Fset, file, pkg.TypesInfo, src)
				problems[name] = append(problems[name], p...)
				edits[name] = append(edits[name], ed...)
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
				if e := apply(name, edits[name]); e != nil {
					fail(e)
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

func fail(e error) {
	fmt.Fprintln(os.Stderr, "stylecheck:", e)
	os.Exit(2)
}

// apply makes edits, which don't overlap, to a file.
func apply(name string, edits []edit) error {
	src, e := os.ReadFile(name)
	if e != nil {
		return e
	}
	slices.SortFunc(edits, func(a, b edit) int { return b.start - a.start })
	for _, ed := range edits {
		src = append(src[:ed.start:ed.start], append([]byte(ed.text), src[ed.end:]...)...)
	}
	return os.WriteFile(name, src, 0644)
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
			if !slices.Equal(values, sorted) && lineOf(src, offset(cc.Case)) == lineOf(src, offset(cc.Colon)) {
				changed = true
				problems = append(problems, fmt.Sprintf("%d: case values not in order: %s", fset.Position(cc.Case).Line, strings.Join(values, ", ")))
				head := string(src[offset(cc.Case):offset(cc.Colon)])
				body = strings.Replace(body, head, "case "+strings.Join(sorted, ", "), 1)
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
