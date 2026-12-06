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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/IwatsukaYura/mutie/internal/configuration"
	"github.com/IwatsukaYura/mutie/internal/engine/workdir"
	"github.com/IwatsukaYura/mutie/internal/gomodule"
	"github.com/IwatsukaYura/mutie/internal/log"
	"github.com/IwatsukaYura/mutie/internal/mutator"
)

// runCalc has one mutant of each verdict: tests catch Add's, miss Positive's
// boundary, Concat's cannot compile, Between's fails go vet and Spin's never
// ends.
const runCalc = `package calc

func Add(a, b int) int { return a + b }

func Positive(a int) bool { return a > 0 }

func Concat(a, b string) string { return a + b }

func Spin(n int) int {
	c := 0
	for i := 0; i < n; i++ {
		c += i
	}
	return c
}

func Between(x int) bool { return x != 1 && x != 2 }
`

const runCalcTest = `package calc

import "testing"

func TestAdd(t *testing.T) {
	if Add(1, 2) != 3 {
		t.Fatal("Add")
	}
}

func TestPositive(t *testing.T) {
	if !Positive(5) {
		t.Fatal("Positive")
	}
}

func TestConcat(t *testing.T) {
	_ = Concat("a", "b")
}

func TestBetween(t *testing.T) {
	if Between(1) || !Between(3) {
		t.Fatal("Between")
	}
}

func TestSpin(t *testing.T) {
	if Spin(3) != 3 {
		t.Fatal("Spin")
	}
}
`

// TestSchemataPrepareAndRunJudgeEachMutant prepares a module's mutants and
// tests them from the schemata binaries, and requires the verdict go test
// gives each.
func TestSchemataPrepareAndRunJudgeEachMutant(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a module's tests")
	}
	dir := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":       "module example.com/calc\n\ngo 1.22\n",
		"calc.go":      runCalc,
		"calc_test.go": runCalcTest,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mod := gomodule.GoModule{Name: "example.com/calc", Root: dir, CallingDir: "."}
	configuration.Set(configuration.UnleashSchemataKey, true)
	configuration.Set(configuration.UnleashTimeoutCoefficientKey, 5)
	log.Init(os.Stdout, os.Stderr)
	defer log.Reset()
	defer configuration.Reset()

	muts := sourceMutants(t, runCalc)
	dealer := NewExecutorDealer(mod, workdir.NewCachedDealer(t.TempDir()), time.Second)
	all := make([]mutator.Mutator, len(muts))
	for i, m := range muts {
		all[i] = m
	}
	if got := dealer.Prepare(context.Background(), all); len(got) != len(all) {
		t.Fatalf("Prepare returned %d mutants, want %d", len(got), len(all))
	}
	if dealer.schemata == nil {
		t.Fatal("Prepare prepared nothing")
	}
	testParityMutants(dealer, muts)
	testSchemataEnvHasTheGoroot(t, dealer.schemata.env)

	type key struct {
		typ       mutator.Type
		line, col int
	}
	want := map[key]mutator.Status{
		{mutator.ArithmeticBase, 3, 35}:        mutator.Killed,
		{mutator.ConditionalsBoundary, 5, 38}:  mutator.Lived,
		{mutator.ConditionalsNegation, 5, 38}:  mutator.Killed,
		{mutator.ArithmeticBase, 7, 44}:        mutator.NotViable,
		{mutator.ConditionalsBoundary, 11, 16}: mutator.Killed,
		{mutator.ConditionalsNegation, 11, 16}: mutator.Killed,
		{mutator.IncrementDecrement, 11, 22}:   mutator.TimedOut,
		{mutator.InvertAssignments, 12, 5}:     mutator.Killed,
		{mutator.RemoveSelfAssignments, 12, 5}: mutator.Killed,
		{mutator.ConditionalsNegation, 17, 37}: mutator.Killed,
		{mutator.InvertLogical, 17, 42}:        mutator.NotViable,
		{mutator.ConditionalsNegation, 17, 47}: mutator.Killed,
	}
	if len(muts) != len(want) {
		t.Fatalf("found %d mutants, want %d", len(muts), len(want))
	}
	for _, m := range muts {
		k := key{m.Type(), m.Position().Line, m.Position().Column}
		if w, ok := want[k]; !ok || m.Status() != w {
			t.Errorf("%s at %s: got %s, want %s", m.Type(), m.Position(), m.Status(), w)
		}
		if dealer.schemata.ready[m] == nil {
			if _, decided := dealer.schemata.decided[m]; !decided {
				t.Errorf("%s at %s was not compiled into the schema", m.Type(), m.Position())
			}
		}
	}
}

// testSchemataEnvHasTheGoroot requires the test binaries' environment to
// name the GOROOT of the go command and put its bin directory first in PATH,
// as go test does for the binaries it runs.
func testSchemataEnvHasTheGoroot(t *testing.T, env []string) {
	t.Helper()
	out, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatalf("go env GOROOT: %v", err)
	}
	goroot := strings.TrimSpace(string(out))
	last := func(name string) string {
		v := ""
		for _, kv := range env {
			if s, ok := strings.CutPrefix(kv, name+"="); ok {
				v = s
			}
		}

		return v
	}
	if got := last("GOROOT"); got != goroot {
		t.Errorf("GOROOT is %q, want %q", got, goroot)
	}
	if got, want := last("PATH"), filepath.Join(goroot, "bin")+string(os.PathListSeparator); !strings.HasPrefix(got, want) {
		t.Errorf("PATH is %q, want it to start with %q", got, want)
	}
}
