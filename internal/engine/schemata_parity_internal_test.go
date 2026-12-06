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
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/IwatsukaYura/mutie/internal/configuration"
	"github.com/IwatsukaYura/mutie/internal/engine/workdir"
	"github.com/IwatsukaYura/mutie/internal/engine/workerpool"
	"github.com/IwatsukaYura/mutie/internal/gomodule"
	"github.com/IwatsukaYura/mutie/internal/log"
	"github.com/IwatsukaYura/mutie/internal/mutator"
)

// parityCalc exercises what a body copy must preserve: labels, named results,
// defers, generics, methods, closures, a package-level function literal, the
// positions runtime.Caller reports, mutants that do not compile or fail vet,
// a mutant that never ends, and a body schemata cannot copy (Redecl). No
// mutant may allocate without end: on a CI runner that ends the runner.
const parityCalc = `package calc

import (
	"errors"
	"fmt"
	"runtime"
	"strconv"
	// No strings.Builder: a mutant must not allocate without end.
)

var squares = func() [4]int {
	var m [4]int
	for i := 0; i < 4; i++ {
		m[i] = i * i
	}
	return m
}()

func Add(a, b int) int { return a + b }

func Sum(xs []int) (total int) {
outer:
	for i := 0; i < len(xs); i++ {
		if xs[i] < 0 {
			continue outer
		}
		total += xs[i]
	}
	return
}

func Clamp(x, lo, hi int) int {
	if x < lo {
		return lo
	}
	if x > hi {
		return hi
	}
	return x
}

func Repeat(buf *[4]byte, n int) {
	for i := 0; i < n; i++ {
		buf[i] = 'x'
	}
}

func Max[T int | float64](a, b T) T {
	if a >= b {
		return a
	}
	return b
}

type Counter struct{ n int }

func (c *Counter) Inc() { c.n++ }

func Where() int {
	_, _, line, _ := runtime.Caller(0)
	return line + 0
}

func Safe(a, b int) (q int, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.New("division by zero")
		}
	}()
	q = a / b
	return
}

func Between(x int) bool { return x != 1 && x != 2 }

func Concat(a, b string) string { return a + b }

func Spin(n int) int {
	c := 0
	for i := 0; i < n; i++ {
		c += i
	}
	return c
}

func Describe(x int) string { return fmt.Sprintf("%d", x*2) }

func Bits(a, b uint) uint { return a&b | a<<1 }

func Neg(x int) int { return -x }

func Apply(xs []int, f func(int) int) []int {
	out := make([]int, 0, len(xs))
	for _, x := range xs {
		out = append(out, f(x)+1)
	}
	return out
}

func Redecl(a int) (r int, err error) {
	v, err := strconv.Atoi("1")
	return a + v, err
}
`

const parityCalcTest = `package calc

import (
	"testing"
)

func TestSquares(t *testing.T) {
	if squares[3] != 9 {
		t.Fatal(squares)
	}
}

func TestAdd(t *testing.T) {
	if Add(1, 2) != 3 {
		t.Fatal("Add")
	}
}

func TestSum(t *testing.T) {
	if Sum([]int{1, -5, 2}) != 3 {
		t.Fatal("Sum")
	}
}

func TestClamp(t *testing.T) {
	if Clamp(5, 0, 3) != 3 || Clamp(-1, 0, 3) != 0 {
		t.Fatal("Clamp")
	}
}

func TestRepeat(t *testing.T) {
	var buf [4]byte
	Repeat(&buf, 2)
	if string(buf[:]) != "xx\x00\x00" {
		t.Fatalf("%q", buf)
	}
}

func TestMax(t *testing.T) {
	if Max(1, 2) != 2 {
		t.Fatal("Max")
	}
}

func TestCounter(t *testing.T) {
	var c Counter
	c.Inc()
	if c.n != 1 {
		t.Fatal(c.n)
	}
}

func TestWhere(t *testing.T) {
	if got := Where(); got != 60 {
		t.Fatalf("runtime.Caller reported line %d", got)
	}
}

func TestSafe(t *testing.T) {
	if _, err := Safe(1, 0); err == nil {
		t.Fatal("no error")
	}
	if q, _ := Safe(6, 3); q != 2 {
		t.Fatal(q)
	}
}

func TestBetween(t *testing.T) {
	if Between(1) || !Between(3) {
		t.Fatal("Between")
	}
}

func TestConcat(t *testing.T) {
	if Concat("a", "b") != "ab" {
		t.Fatal("Concat")
	}
}

func TestSpin(t *testing.T) {
	if Spin(4) != 6 {
		t.Fatal("Spin")
	}
}

func TestDescribe(t *testing.T) {
	if Describe(2) == "" {
		t.Fatal("Describe")
	}
}

func TestBits(t *testing.T) {
	_ = Bits(3, 5)
}

func TestNeg(t *testing.T) {
	if Neg(2) != -2 {
		t.Fatal("Neg")
	}
}

func TestRedecl(t *testing.T) {
	if r, _ := Redecl(1); r != 2 {
		t.Fatal(r)
	}
}
`

const parityExtTest = `package calc_test

import (
	"testing"

	"example.com/calc"
)

func TestApply(t *testing.T) {
	got := calc.Apply([]int{1}, func(x int) int { return x * 3 })
	if got[0] != 4 {
		t.Fatal(got)
	}
}
`

func writeParityModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":       "module example.com/calc\n\ngo 1.22\n",
		"calc.go":      parityCalc,
		"calc_test.go": parityCalcTest,
		"ext_test.go":  parityExtTest,
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

// parityMutants returns every mutant of calc.go, as the engine finds them.
func parityMutants(t *testing.T) []*TokenMutator {
	t.Helper()

	return sourceMutants(t, parityCalc)
}

// sourceMutants returns every mutant of src, the calc.go of module
// example.com/calc, as the engine finds them.
func sourceMutants(t *testing.T, src string) []*TokenMutator {
	t.Helper()
	set := token.NewFileSet()
	f, err := parser.ParseFile(set, "calc.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	var muts []*TokenMutator
	ast.Inspect(f, func(n ast.Node) bool {
		tn, ok := NewTokenNode(n)
		if !ok {
			return true
		}
		for _, mt := range TokenMutantType[tn.Tok()] {
			if !tn.fits(mt) {
				continue
			}
			m := NewTokenMutant("example.com/calc", set, f, tn)
			m.SetType(mt)
			m.SetID(fmt.Sprintf("m%d-%s", len(muts), mt))
			m.SetStatus(mutator.Runnable)
			muts = append(muts, m)
		}

		return true
	})

	return muts
}

// testParityMutants tests muts with dealer, each on a worker of its own, at
// most NumCPU at once.
func testParityMutants(dealer *MutantExecutorDealer, muts []*TokenMutator) {
	outCh := make(chan mutator.Mutator, len(muts))
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.NumCPU())
	for i, m := range muts {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots }()
			dealer.NewExecutor(m, outCh, &wg).Start(&workerpool.Worker{Name: "parity", ID: i})
		}()
	}
	wg.Wait()
	close(outCh)
}

// TestSchemataMatchesGoTestPerMutant tests every mutant of a module twice, once
// with a go test run each and once through schemata, and requires the same
// verdict, tests run and snippets for each.
func TestSchemataMatchesGoTestPerMutant(t *testing.T) {
	// It runs go test for every mutant twice and takes minutes. Run alone, it
	// keeps the timeouts it compares honest; run beside other suites, or as
	// the test of a mutant in mutie's own mutation run, it only slows them.
	if os.Getenv("MUTIE_TEST_PARITY") == "" {
		t.Skip("set MUTIE_TEST_PARITY=1 to run; it builds and runs a module's tests for every mutant")
	}
	dir := writeParityModule(t)
	mod := gomodule.GoModule{Name: "example.com/calc", Root: dir, CallingDir: "."}
	configuration.Set(configuration.UnleashTimeoutCoefficientKey, 60)
	log.Init(os.Stdout, os.Stderr)
	defer log.Reset()
	defer configuration.Reset()

	classic := parityMutants(t)
	wdClassic := workdir.NewCachedDealer(t.TempDir())
	testParityMutants(NewExecutorDealer(mod, wdClassic, time.Second), classic)

	configuration.Set(configuration.UnleashSchemataKey, true)
	schemata := parityMutants(t)
	wdSchemata := workdir.NewCachedDealer(t.TempDir())
	dealer := NewExecutorDealer(mod, wdSchemata, time.Second)
	all := make([]mutator.Mutator, len(schemata))
	for i, m := range schemata {
		all[i] = m
	}
	dealer.Prepare(context.Background(), all)
	if dealer.schemata == nil {
		t.Fatal("Prepare prepared nothing")
	}
	testParityMutants(dealer, schemata)

	seen := make(map[mutator.Status]int)
	for i := range classic {
		c, s := classic[i], schemata[i]
		seen[c.Status()]++
		if c.Status() != s.Status() {
			t.Errorf("%s %s at %s: go test says %s, schemata %s", c.ID(), c.Type(), c.Position(), c.Status(), s.Status())
		}
		if string(c.OrigSnippet()) != string(s.OrigSnippet()) || string(c.MutatedSnippet()) != string(s.MutatedSnippet()) {
			t.Errorf("%s: snippets differ:\n%s\n---\n%s", c.ID(), c.MutatedSnippet(), s.MutatedSnippet())
		}
	}
	for _, want := range []mutator.Status{mutator.Killed, mutator.Lived, mutator.NotViable, mutator.TimedOut} {
		if seen[want] == 0 {
			t.Errorf("the fixture produced no %s mutant: %v", want, seen)
		}
	}

	// Only Redecl's mutants need a go test run of their own.
	compiled := len(dealer.schemata.ready) + len(dealer.schemata.decided)
	fallback := 0
	for _, m := range schemata {
		if dealer.schemata.ready[m] == nil {
			if _, ok := dealer.schemata.decided[m]; !ok {
				fallback++
				if line := m.Position().Line; line < 100 && line != 48 { // 48: a type constraint, outside any body
					t.Errorf("%s at %s was not compiled into the schema", m.ID(), m.Position())
				}
			}
		}
	}
	if fallback == 0 || compiled == 0 {
		t.Errorf("compiled %d, fell back %d: want both", compiled, fallback)
	}
}
