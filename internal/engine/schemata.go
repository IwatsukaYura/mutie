/*
 * Copyright 2022 The Gremlins Authors
 *
 *    Licensed under the Apache License, Version 2.0 (the "License");
 *    you may not use this file except in compliance with the License.
 *    You may obtain a copy of the License at
 *
 *        http://www.apache.org/licenses/LICENSE-2.0
 *
 *    Unless required by applicable law or agreed to in writing, software
 *    distributed under the License is distributed on an "AS IS" BASIS,
 *    WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *    See the License for the specific language governing permissions and
 *    limitations under the License.
 */

package engine

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/IwatsukaYura/mutie/internal/mutator"
)

// Mutant schemata.
//
// Instead of building one test binary per mutant, every mutant of a package is
// compiled into a single test binary, behind a switch read from the
// environment. The body of each function holding mutants becomes a switch
// over the active mutant, holding the original body and, after it, a copy of
// the body per mutant, with that mutant's token replaced:
//
//	func F(a, b int) int { switch S { default:
//		return a + b
//	case -1: {
//		return a + b
//	}
//	case 7: {
//		return a  -  b
//	}
//	}}
//
// With S unset the original body runs. A copy shares the scope of the
// original body's parameters and results, so the mutated body behaves as it
// would in the function itself, and line directives give the copy the
// positions of the original, for the code that reads them (runtime.Caller,
// panics). Mutants that cannot be expressed this way are tested as before, one
// go test run each.

// schemataNeutral selects the neutral copies, which mutate nothing.
const schemataNeutral = -1

// SchemataEnv is the environment variable that selects the active mutant in a
// schemata test binary. Zero, or unset, selects none.
const SchemataEnv = "MUTIE_SCHEMATA_MUTANT"

// schemataMutant is a mutant compiled into a schemata binary.
type schemataMutant struct {
	mut    *TokenMutator
	fn     *schemataFunc
	id     int
	off    int // offset of the mutated token in the original file
	oldTok token.Token
	newTok token.Token
	// inLoopControl is set when the token is in a for loop's condition or
	// post statement, where a mutant is likely to loop for ever.
	inLoopControl bool
}

// schemataFunc is a function declaration holding schemata mutants.
type schemataFunc struct {
	labels  []*ast.Ident // label names declared or referenced in the body
	mutants []*schemataMutant
	lbrace  int // offset of the body's opening brace
	rbrace  int // offset of the body's closing brace
	// results is the source of the function's results, as in "(n int, err
	// error)", or empty.
	results string
}

// schemataFile is a source file holding schemata mutants.
type schemataFile struct {
	fset  *token.FileSet
	ast   *ast.File
	path  string // absolute
	src   []byte
	funcs []*schemataFunc // ordered by position
	// wrap puts each copy in a function literal called in place, so the
	// copies do not grow the stack frame of the function: deep recursion
	// can overflow the stack with copies inline.
	wrap bool
}

// copyRegion is the byte range of a mutant's body copy in a rendered file.
type copyRegion struct {
	mutant     *schemataMutant
	start, end int
}

// maxCopiedBytes bounds the size of the copies of one function body, so that a
// long function with many mutants does not make a package slow to compile.
const maxCopiedBytes = 4 << 20

// errIneligible marks a mutant that schemata cannot express. It is tested one
// go test run at a time instead.
var errIneligible = errors.New("not expressible in a schema")

// loadSchemataFile parses the file at path for schemata.
func loadSchemataFile(path string) (*schemataFile, error) {
	src, err := os.ReadFile(path) //nolint:gosec // the path is a source file of the module under test
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	sf := &schemataFile{fset: fset, ast: f, path: path, src: src}
	if !sf.supported() {
		return sf, fmt.Errorf("%s: %w", path, errIneligible)
	}

	return sf, nil
}

// supported reports whether the file can hold schemata: positions are only
// restored for files without line directives of their own, and cgo files are
// built by a different pipeline.
func (sf *schemataFile) supported() bool {
	for _, imp := range sf.ast.Imports {
		if imp.Path.Value == `"C"` {
			return false
		}
	}
	for _, cg := range sf.ast.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//line ") || strings.HasPrefix(c.Text, "/*line ") {
				return false
			}
		}
	}

	return true
}

// add registers the mutant m, whose token is at offset off, with its id.
func (sf *schemataFile) add(m *TokenMutator, off, id int) (*schemataMutant, error) {
	fd := sf.enclosingFunc(off)
	if fd == nil {
		return nil, fmt.Errorf("%s: not in a function body: %w", m.Position(), errIneligible)
	}
	oldTok, ok := sf.tokenAt(fd.body, off)
	if !ok {
		return nil, fmt.Errorf("%s: no mutable token at offset %d: %w", m.Position(), off, errIneligible)
	}
	newTok, ok := tokenMutations[m.Type()][oldTok]
	if !ok {
		return nil, fmt.Errorf("%s: no %s mutation of %s: %w", m.Position(), m.Type(), oldTok, errIneligible)
	}
	if !bytes.HasPrefix(sf.src[off:], []byte(oldTok.String())) {
		return nil, fmt.Errorf("%s: source does not hold %s: %w", m.Position(), oldTok, errIneligible)
	}

	fn, err := sf.funcFor(fd)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", m.Position(), err)
	}
	if (len(fn.mutants)+1)*(fn.rbrace-fn.lbrace) > maxCopiedBytes { //nomutant:arithmetic-base,conditionals-boundary the bound only picks schemata or go test, which give the same verdicts
		return nil, fmt.Errorf("%s: the copies of the body would pass %d bytes: %w", m.Position(), maxCopiedBytes, errIneligible)
	}
	sm := &schemataMutant{mut: m, fn: fn, id: id, off: off, oldTok: oldTok, newTok: newTok, inLoopControl: sf.inLoopControl(fd.body, off)}
	fn.mutants = append(fn.mutants, sm)

	return sm, nil
}

// funcBody is a function whose body can hold copies: a declared function, or a
// function literal outside any, as in a package-level variable's initializer.
type funcBody struct {
	recv *ast.FieldList
	typ  *ast.FuncType
	body *ast.BlockStmt
}

// enclosingFunc returns the function whose body holds offset off: the declared
// function, or else the outermost function literal.
func (sf *schemataFile) enclosingFunc(off int) *funcBody {
	base := sf.fset.File(sf.ast.Pos()).Base()
	inside := func(b *ast.BlockStmt) bool {
		return b != nil && off > int(b.Lbrace)-base && off < int(b.Rbrace)-base //nomutant:conditionals-boundary a mutated token is never at a brace
	}
	for _, d := range sf.ast.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok {
			if inside(fd.Body) {
				return &funcBody{recv: fd.Recv, typ: fd.Type, body: fd.Body}
			}

			continue
		}
		var found *funcBody
		ast.Inspect(d, func(n ast.Node) bool {
			if found != nil {
				return false
			}
			if fl, ok := n.(*ast.FuncLit); ok && inside(fl.Body) {
				found = &funcBody{typ: fl.Type, body: fl.Body}

				return false
			}

			return true
		})
		if found != nil {
			return found
		}
	}

	return nil
}

// inLoopControl reports whether offset off is in the condition or the post
// statement of a for loop of body.
func (sf *schemataFile) inLoopControl(body *ast.BlockStmt, off int) bool {
	base := sf.fset.File(sf.ast.Pos()).Base()
	in := func(n ast.Node) bool {
		return n != nil && off >= int(n.Pos())-base && off < int(n.End())-base
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if f, ok := n.(*ast.ForStmt); ok && ((f.Cond != nil && in(f.Cond)) || (f.Post != nil && in(f.Post))) {
			found = true
		}

		return !found
	})

	return found
}

// tokenAt returns the token of the mutable node of body at offset off.
func (sf *schemataFile) tokenAt(body *ast.BlockStmt, off int) (token.Token, bool) {
	base := sf.fset.File(sf.ast.Pos()).Base()
	var tok token.Token
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		if tn, ok := NewTokenNode(n); ok && int(tn.TokPos)-base == off {
			tok, found = tn.Tok(), true

			return false
		}

		return true
	})

	return tok, found
}

// funcFor returns the schemataFunc of fd, creating it on first use.
func (sf *schemataFile) funcFor(fd *funcBody) (*schemataFunc, error) {
	base := sf.fset.File(sf.ast.Pos()).Base()
	lb := int(fd.body.Lbrace) - base
	for _, fn := range sf.funcs {
		if fn.lbrace == lb {
			return fn, nil
		}
	}
	if redeclaresSignature(fd) {
		return nil, fmt.Errorf("the body redeclares a parameter or result: %w", errIneligible)
	}
	var results string
	if r := fd.typ.Results; r != nil && len(r.List) > 0 { //nomutant:conditionals-boundary the parser gives no results a nil list, never an empty one
		results = string(sf.src[int(r.Pos())-base : int(r.End())-base])
	}
	fn := &schemataFunc{
		results: results,
		lbrace:  lb,
		rbrace:  int(fd.body.Rbrace) - base,
		labels:  labelIdents(fd.body),
	}
	sf.funcs = append(sf.funcs, fn)
	sort.Slice(sf.funcs, func(i, j int) bool { return sf.funcs[i].lbrace < sf.funcs[j].lbrace }) //nomutant:conditionals-boundary no two bodies share a brace

	return fn, nil
}

// redeclaresSignature reports whether a short variable declaration at the top
// level of fd's body names a receiver, parameter or result. At the top level
// it reuses that variable; in a copy, one block down, it would declare a new
// one, so the copy would not behave as the body.
func redeclaresSignature(fd *funcBody) bool {
	sig := make(map[string]bool)
	for _, fl := range []*ast.FieldList{fd.recv, fd.typ.Params, fd.typ.Results} {
		if fl == nil {
			continue
		}
		for _, f := range fl.List {
			for _, n := range f.Names {
				sig[n.Name] = true
			}
		}
	}
	for _, st := range fd.body.List {
		as, ok := st.(*ast.AssignStmt)
		if !ok || as.Tok != token.DEFINE {
			continue
		}
		for _, l := range as.Lhs {
			if id, ok := l.(*ast.Ident); ok && sig[id.Name] {
				return true
			}
		}
	}

	return false
}

// labelIdents returns every label declared or referenced in body. Labels are
// scoped to the function, so a copy must rename its own.
func labelIdents(body *ast.BlockStmt) []*ast.Ident {
	var ids []*ast.Ident
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.LabeledStmt:
			ids = append(ids, n.Label)
		case *ast.BranchStmt:
			if n.Label != nil {
				ids = append(ids, n.Label)
			}
		}

		return true
	})

	return ids
}

// schemataNames are the identifiers the generated code declares in a package,
// chosen to collide with nothing in it.
type schemataNames struct {
	active  string // the variable holding the active mutant
	os      string // the import name of package os
	strconv string // the import name of package strconv
}

// newSchemataNames picks names that occur nowhere in the sources of dir.
func newSchemataNames(dir string) (schemataNames, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return schemataNames{}, err
	}
	var all [][]byte
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // a source file of the module under test
		if err != nil {
			return schemataNames{}, err
		}
		all = append(all, b)
	}
	taken := func(s string) bool {
		return slices.ContainsFunc(all, func(b []byte) bool { return bytes.Contains(b, []byte(s)) })
	}
	prefix := "_mutieSchemata"
	for i := 0; taken(prefix); i++ {
		prefix = "_mutieSchemata" + strconv.Itoa(i)
	}

	return schemataNames{active: prefix, os: prefix + "OS", strconv: prefix + "Strconv"}, nil
}

// schemataSource is the file declaring the active mutant variable of a package.
func schemataSource(pkgName string, n schemataNames) []byte {
	return fmt.Appendf(nil, `// Code generated by mutie. DO NOT EDIT.

package %s

import (
	%s "os"
	%s "strconv"
)

var %s = func() int {
	n, _ := %s.Atoi(%s.Getenv(%q))

	return n
}()
`, pkgName, n.os, n.strconv, n.active, n.strconv, n.os, SchemataEnv)
}

// render returns the file with a copy of its function bodies for every mutant
// active reports true for, and the byte ranges of the copies. With
// lineDirectives the copies take the positions of the original code; without,
// every byte of the output has a position of its own, so that a diagnostic
// tells which copy it is in.
//
// The original body comes first, as the default case of the switch, so the
// compiler numbers its closures (F.func1, ...) as it does without the copies.
// Each function also gets a neutral copy, without any mutation, selected by
// schemataNeutral: a suite that passes with it shows the tests do not tell a
// copy from the original body.
func (sf *schemataFile) render(names schemataNames, active func(*schemataMutant) bool, lineDirectives bool) ([]byte, []copyRegion) {
	var out bytes.Buffer
	var regions []copyRegion
	last := 0
	for _, fn := range sf.funcs {
		var muts []*schemataMutant
		for _, sm := range fn.mutants {
			if active(sm) {
				muts = append(muts, sm)
			}
		}
		if len(muts) == 0 {
			continue
		}
		out.Write(sf.src[last : fn.lbrace+1])
		pos := sf.position(fn.lbrace + 1)
		fmt.Fprintf(&out, " switch %s { default:", names.active)
		if lineDirectives {
			out.WriteString(lineDirective(pos))
		}
		out.Write(sf.src[fn.lbrace+1 : fn.rbrace])
		out.WriteString("\n")
		writeCopy := func(id int, sm *schemataMutant) {
			switch {
			case !sf.wrap:
				fmt.Fprintf(&out, "case %d: {", id)
			case fn.results == "":
				fmt.Fprintf(&out, "case %d: func() {", id)
			default:
				fmt.Fprintf(&out, "case %d: return func() %s {", id, fn.results)
			}
			if lineDirectives {
				out.WriteString(lineDirective(pos))
			}
			start := out.Len()
			out.Write(sf.copiedBody(fn, sm, names))
			regions = append(regions, copyRegion{mutant: sm, start: start, end: out.Len()})
			if sf.wrap {
				out.WriteString("\n}()\n")
			} else {
				out.WriteString("\n}\n")
			}
		}
		writeCopy(schemataNeutral, nil)
		for _, sm := range muts {
			writeCopy(sm.id, sm)
		}
		out.WriteString("}")
		if lineDirectives {
			out.WriteString(lineDirective(sf.position(fn.rbrace)))
		}
		last = fn.rbrace
	}
	out.Write(sf.src[last:])

	return out.Bytes(), regions
}

func (sf *schemataFile) position(off int) token.Position {
	return sf.fset.PositionFor(sf.fset.File(sf.ast.Pos()).Pos(off), false)
}

// lineDirective gives the code that follows it the position pos.
func lineDirective(pos token.Position) string {
	return fmt.Sprintf("/*line %s:%d:%d*/", pos.Filename, pos.Line, pos.Column)
}

// copiedBody is the inside of fn's body with the labels renamed apart from
// the original's and, unless sm is nil, sm's token mutated.
func (sf *schemataFile) copiedBody(fn *schemataFunc, sm *schemataMutant, names schemataNames) []byte {
	type edit struct {
		text     string
		off, end int
	}
	suffix := names.active + "N"
	var edits []edit
	if sm != nil {
		suffix = names.active + strconv.Itoa(sm.id)
		// The spaces keep the new token from merging with its neighbours: in
		// a+-b, a bare - would make a--b.
		edits = append(edits, edit{off: sm.off, end: sm.off + len(sm.oldTok.String()), text: " " + sm.newTok.String() + " "})
	}
	base := sf.fset.File(sf.ast.Pos()).Base()
	for _, l := range fn.labels {
		off := int(l.Pos()) - base
		edits = append(edits, edit{off: off, end: off + len(l.Name), text: l.Name + suffix})
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].off < edits[j].off }) //nomutant:conditionals-boundary no two edits share an offset

	var b bytes.Buffer
	cur := fn.lbrace + 1
	for _, e := range edits {
		b.Write(sf.src[cur:e.off])
		b.WriteString(e.text)
		cur = e.end
	}
	b.Write(sf.src[cur:fn.rbrace])

	return b.Bytes()
}

// mutatorTokenOffset returns the byte offset of m's token in its file.
func mutatorTokenOffset(m *TokenMutator) int {
	return m.fs.PositionFor(m.tokenNode.TokPos, false).Offset
}

// schemataEligibleStatus reports whether a mutant of status s is to be tested.
func schemataEligibleStatus(s mutator.Status) bool {
	return s == mutator.Runnable
}
