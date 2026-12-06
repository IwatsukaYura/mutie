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
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/IwatsukaYura/mutie/internal/mutator"
)

// schemataFixture writes src as a.go in a new directory, loads it for schemata
// and returns it with the mutants of type mt at the tokens tok, in order.
func schemataFixture(t *testing.T, src string, mt mutator.Type, tok token.Token) (*schemataFile, []*TokenMutator) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a.go")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	sf, err := loadSchemataFile(path)
	if err != nil {
		t.Fatal(err)
	}
	set := token.NewFileSet()
	f, err := parser.ParseFile(set, "a.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	var muts []*TokenMutator
	ast.Inspect(f, func(n ast.Node) bool {
		if tn, ok := NewTokenNode(n); ok && tn.Tok() == tok {
			m := NewTokenMutant("example.com/a", set, f, tn)
			m.SetType(mt)
			muts = append(muts, m)
		}

		return true
	})

	return sf, muts
}

var testNames = schemataNames{active: "_S", os: "_SOS", strconv: "_SStrconv"}

func all(*schemataMutant) bool { return true }

// parses requires src to be valid Go.
func parses(t *testing.T, src []byte) {
	t.Helper()
	if _, err := parser.ParseFile(token.NewFileSet(), "a.go", src, 0); err != nil {
		t.Fatalf("rendered file does not parse: %v\n%s", err, src)
	}
}

func TestSchemataRenderCopiesTheBodyPerMutant(t *testing.T) {
	src := "package a\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"
	sf, muts := schemataFixture(t, src, mutator.ArithmeticBase, token.ADD)
	if _, err := sf.add(muts[0], mutatorTokenOffset(muts[0]), 7); err != nil {
		t.Fatal(err)
	}

	got, regions := sf.render(testNames, all, false)

	want := "package a\n\nfunc Add(a, b int) int { switch _S { default:\n\treturn a + b\n\n" +
		"case -1: {\n\treturn a + b\n\n}\n" +
		"case 7: {\n\treturn a  -  b\n\n}\n}}\n"
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if len(regions) != 2 || regions[0].mutant != nil || regions[1].mutant == nil ||
		string(got[regions[1].start:regions[1].end]) != "\n\treturn a  -  b\n" {
		t.Errorf("regions: %+v", regions)
	}
	parses(t, got)
}

func TestSchemataRenderKeepsAVoidBodyFallingThrough(t *testing.T) {
	src := "package a\n\nfunc Inc(p *int) {\n\t*p++\n}\n"
	sf, muts := schemataFixture(t, src, mutator.IncrementDecrement, token.INC)
	if _, err := sf.add(muts[0], mutatorTokenOffset(muts[0]), 1); err != nil {
		t.Fatal(err)
	}

	got, _ := sf.render(testNames, all, false)

	want := "package a\n\nfunc Inc(p *int) { switch _S { default:\n\t*p++\n\n" +
		"case -1: {\n\t*p++\n\n}\n" +
		"case 1: {\n\t*p -- \n\n}\n}}\n"
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	parses(t, got)
}

func TestSchemataRenderWrapsTheCopies(t *testing.T) {
	src := "package a\n\nfunc Div(a, b int) (q int, err error) {\n\tq = a / b\n\treturn\n}\n\nfunc Inc(p *int) {\n\t*p++\n}\n"
	sf, quo := schemataFixture(t, src, mutator.ArithmeticBase, token.QUO)
	_, inc := schemataFixture(t, src, mutator.IncrementDecrement, token.INC)
	sf.wrap = true
	for i, m := range append(quo, inc...) {
		if _, err := sf.add(m, mutatorTokenOffset(m), i+1); err != nil {
			t.Fatal(err)
		}
	}

	got, _ := sf.render(testNames, all, false)

	for _, want := range []string{
		"case 1: return func() (q int, err error) {\n\tq = a  *  b\n\treturn\n\n}()\n",
		"case 2: func() {\n\t*p -- \n\n}()\n",
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("want %q in:\n%s", want, got)
		}
	}
	parses(t, got)
}

func TestSchemataRenderRenamesTheLabelsOfACopy(t *testing.T) {
	src := "package a\n\nfunc F(n int) (c int) {\nouter:\n\tfor i := 0; i < n; i++ {\n\t\tif i > 2 {\n\t\t\tbreak outer\n\t\t}\n\t\tc++\n\t}\n\treturn\n}\n"
	sf, muts := schemataFixture(t, src, mutator.IncrementDecrement, token.INC)
	for i, m := range muts {
		if _, err := sf.add(m, mutatorTokenOffset(m), i+1); err != nil {
			t.Fatal(err)
		}
	}

	got, regions := sf.render(testNames, all, false)

	if len(regions) != 3 {
		t.Fatalf("got %d copies, want the neutral one and 2", len(regions))
	}
	for _, r := range regions {
		body := string(got[r.start:r.end])
		label := "outer_SN"
		if r.mutant != nil {
			label = "outer_S" + strconv.Itoa(r.mutant.id)
		}
		if strings.Count(body, label) != 2 || strings.Contains(body, "outer:") {
			t.Errorf("copy %s keeps the original labels:\n%s", label, body)
		}
	}
	if strings.Count(string(got), "outer:") != 1 {
		t.Errorf("the original body lost its label:\n%s", got)
	}
	parses(t, got)
}

func TestSchemataRenderGivesCopiesTheOriginalPositions(t *testing.T) {
	src := "package a\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"
	sf, muts := schemataFixture(t, src, mutator.ArithmeticBase, token.ADD)
	if _, err := sf.add(muts[0], mutatorTokenOffset(muts[0]), 1); err != nil {
		t.Fatal(err)
	}

	got, _ := sf.render(testNames, all, true)

	dir := "/*line " + sf.path + ":3:25*/"
	if strings.Count(string(got), dir) != 3 {
		t.Errorf("want the original body and both copies to start at 3:25:\n%s", got)
	}
	if !strings.Contains(string(got), "}/*line "+sf.path+":5:1*/}") {
		t.Errorf("want the closing brace back at 5:1:\n%s", got)
	}
	set := token.NewFileSet()
	f, err := parser.ParseFile(set, sf.path, got, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Every return must be reported at line 4, as in the original.
	var lines []int
	ast.Inspect(f, func(n ast.Node) bool {
		if r, ok := n.(*ast.ReturnStmt); ok {
			lines = append(lines, set.Position(r.Pos()).Line)
		}

		return true
	})
	if !slices.Equal(lines, []int{4, 4, 4}) {
		t.Errorf("returns at lines %v, want [4 4 4]", lines)
	}
}

func TestSchemataRenderSpacesTheMutatedToken(t *testing.T) {
	// Without spaces, a+-b mutated to a-  -b would read a--b.
	src := "package a\n\nfunc F(a, b int) int { return a+-b }\n"
	sf, muts := schemataFixture(t, src, mutator.ArithmeticBase, token.ADD)
	if _, err := sf.add(muts[0], mutatorTokenOffset(muts[0]), 1); err != nil {
		t.Fatal(err)
	}

	got, _ := sf.render(testNames, all, false)

	if !strings.Contains(string(got), "return a - -b") {
		t.Errorf("got:\n%s", got)
	}
	parses(t, got)
}

func TestSchemataRenderCopiesAPackageLevelFunctionLiteral(t *testing.T) {
	src := "package a\n\nvar x = func() int {\n\treturn 1 + 2\n}()\n"
	sf, muts := schemataFixture(t, src, mutator.ArithmeticBase, token.ADD)
	if _, err := sf.add(muts[0], mutatorTokenOffset(muts[0]), 1); err != nil {
		t.Fatal(err)
	}

	got, regions := sf.render(testNames, all, false)

	if len(regions) != 2 {
		t.Fatalf("got %d copies, want the neutral one and 1:\n%s", len(regions), got)
	}
	parses(t, got)
}

func TestSchemataRenderLeavesInactiveMutantsOut(t *testing.T) {
	src := "package a\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"
	sf, muts := schemataFixture(t, src, mutator.ArithmeticBase, token.ADD)
	if _, err := sf.add(muts[0], mutatorTokenOffset(muts[0]), 1); err != nil {
		t.Fatal(err)
	}

	got, regions := sf.render(testNames, func(*schemataMutant) bool { return false }, true)

	if string(got) != src || len(regions) != 0 {
		t.Errorf("got:\n%s", got)
	}
}

func TestSchemataAddRefusesWhatACopyCannotExpress(t *testing.T) {
	tests := []struct {
		name string
		src  string
		mt   mutator.Type
		tok  token.Token
	}{
		{
			name: "package-level expression",
			src:  "package a\n\nvar x = 1 + 2\n",
			mt:   mutator.ArithmeticBase, tok: token.ADD,
		},
		{
			name: "type constraint",
			src:  "package a\n\nfunc F[T int | float64](a T) T { return a }\n",
			mt:   mutator.InvertBitwise, tok: token.OR,
		},
		{
			name: "short declaration reusing a result",
			src:  "package a\n\nimport \"strconv\"\n\nfunc F(a int) (r int, err error) {\n\tv, err := strconv.Atoi(\"1\")\n\treturn a + v, err\n}\n",
			mt:   mutator.ArithmeticBase, tok: token.ADD,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sf, muts := schemataFixture(t, tc.src, tc.mt, tc.tok)
			if len(muts) == 0 {
				t.Fatal("no mutant")
			}
			_, err := sf.add(muts[0], mutatorTokenOffset(muts[0]), 1)
			if !errors.Is(err, errIneligible) {
				t.Errorf("got %v, want errIneligible", err)
			}
		})
	}
}

func TestSchemataRefusesFilesWithLineDirectivesOrCgo(t *testing.T) {
	for name, src := range map[string]string{
		"line directive": "package a\n\n//line other.go:1\nfunc F() {}\n",
		"cgo":            "package a\n\nimport \"C\"\n\nfunc F() {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "a.go")
			if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadSchemataFile(path); !errors.Is(err, errIneligible) {
				t.Errorf("got %v, want errIneligible", err)
			}
		})
	}
}

func TestNewSchemataNamesAvoidsTheNamesInUse(t *testing.T) {
	dir := t.TempDir()
	src := "package a\n\nvar _mutieSchemata = 1\nvar _mutieSchemata0 = 2\n"
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := newSchemataNames(dir)
	if err != nil {
		t.Fatal(err)
	}

	if got.active != "_mutieSchemata1" {
		t.Errorf("got %q", got.active)
	}
}

func TestLineColOffset(t *testing.T) {
	content := []byte("ab\ncde\n")
	for _, tc := range []struct {
		line, col, want int
		ok              bool
	}{
		{1, 1, 0, true},
		{2, 2, 4, true},
		{3, 1, 7, true},
		{4, 1, 0, false},
		{0, 1, 0, false},
	} {
		got, ok := lineColOffset(content, tc.line, tc.col)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("%d:%d: got %d, %v; want %d, %v", tc.line, tc.col, got, ok, tc.want, tc.ok)
		}
	}
}

func TestSplitPosn(t *testing.T) {
	path, line, col, ok := splitPosn(`C:\a\b.go:12:3`)
	if !ok || path != `C:\a\b.go` || line != 12 || col != 3 {
		t.Errorf("got %q %d %d %v", path, line, col, ok)
	}
	if _, _, _, ok := splitPosn("b.go:x:3"); ok {
		t.Error("accepted a bad line")
	}
}

func TestParseVetJSON(t *testing.T) {
	out := []byte(`# example.com/a
{
	"example.com/a": {
		"printf": [
			{"posn": "/m/a.go:3:44", "end": "/m/a.go:3:46", "message": "bad format"}
		]
	}
}
# example.com/b
{}
`)

	got, err := parseVetJSON(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(got["example.com/a"]) != 1 || got["example.com/a"][0].Posn != "/m/a.go:3:44" {
		t.Errorf("got %+v", got)
	}

	if _, err := parseVetJSON([]byte(`{"p": {"printf": {"error": "boom"}}}`)); err == nil {
		t.Error("accepted an analyzer error")
	}
}

func TestParseTestVetFlagsReadsThePackageUnderTest(t *testing.T) {
	out := []byte(`cat >$WORK/b006/vet.cfg << 'EOF' # internal
{
	"ID": "fmt",
	"VetxOnly": true
}
EOF
cd /m
TERM='dumb' /go/pkg/tool/vet -unsafeptr=false -unreachable=false $WORK/b006/vet.cfg
cat >$WORK/b123/vet.cfg << 'EOF' # internal
{
	"ID": "example.com/a",
	"VetxOnly": false
}
EOF
TERM='dumb' /go/pkg/tool/vet -atomic -bool -printf $WORK/b123/vet.cfg
`)

	got, err := parseTestVetFlags(out)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"-atomic", "-bool", "-printf"}) {
		t.Errorf("got %v", got)
	}

	// On Windows, the go command quotes the arguments holding backslashes.
	win := []byte(`cat >$WORK\b123\vet.cfg << 'EOF' # internal
{
	"ID": "example.com/a",
	"VetxOnly": false
}
EOF
"C:\\go\\pkg\\tool\\windows_amd64\\vet.exe" -atomic -bool "$WORK\\b123\\vet.cfg"
`)
	got, err = parseTestVetFlags(win)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"-atomic", "-bool"}) {
		t.Errorf("windows: got %v", got)
	}

	if _, err := parseTestVetFlags([]byte("nothing\n")); err == nil {
		t.Error("found flags in no vet command")
	}
}
