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
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/IwatsukaYura/mutie/internal/mutator"
)

func TestSplitCmdLine(t *testing.T) {
	tests := []struct {
		line    string
		want    []string
		wantErr bool
	}{
		{line: "vet -a cfg", want: []string{"vet", "-a", "cfg"}},
		{line: "vet\t-a  cfg", want: []string{"vet", "-a", "cfg"}},
		{line: `"C:\\go\\vet.exe" -a "$WORK\\b1\\vet.cfg"`, want: []string{`C:\go\vet.exe`, "-a", `$WORK\b1\vet.cfg`}},
		{line: `vet "a b"`, want: []string{"vet", "a b"}},
		{line: `vet "a\"b"`, want: []string{"vet", `a"b`}},
		{line: `vet "unterminated`, wantErr: true},
		{line: `vet "ends with a backslash\`, wantErr: true},
		{line: `vet "\q"`, wantErr: true},
	}
	for _, tc := range tests {
		got, err := splitCmdLine(tc.line)
		if tc.wantErr {
			if err == nil {
				t.Errorf("%q: want an error, got %q", tc.line, got)
			}

			continue
		}
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%q: got %q, %v, want %q", tc.line, got, err, tc.want)
		}
	}
}

func TestParseTestVetFlagsAcceptsAVetCommandWithoutFlags(t *testing.T) {
	out := []byte(`cat >$WORK/b1/vet.cfg << 'EOF' # internal
{
	"VetxOnly": false
}
EOF
/go/pkg/tool/vet $WORK/b1/vet.cfg
`)
	got, err := parseTestVetFlags(out)
	if err != nil || len(got) != 0 {
		t.Errorf("got %v, %v, want no flags and no error", got, err)
	}
}

func TestParseVetJSONReportsAFailedAnalyzer(t *testing.T) {
	_, err := parseVetJSON([]byte(`{"example.com/a": {"printf": {"error": "it broke"}}}`))
	if err == nil || !strings.Contains(err.Error(), "it broke") {
		t.Errorf("got %v, want the analyzer's error", err)
	}
	_, err = parseVetJSON([]byte(`{"example.com/a": {"printf": {"other": 1}}}`))
	if err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Errorf("got %v, want an unreadable output error", err)
	}
}

func TestRenderedAtFindsTheRegionHoldingAnOffset(t *testing.T) {
	sm := &schemataMutant{id: 1}
	r := rendered{regions: map[string][]copyRegion{"a.go": {{mutant: sm, start: 10, end: 20}}}}
	for off, want := range map[int]bool{9: false, 10: true, 19: true, 20: false} {
		got, _, ok := r.at("a.go", off)
		if ok != want || (ok && got != sm) {
			t.Errorf("offset %d: got %v, %v, want %v", off, got, ok, want)
		}
	}
}

func TestTailWriterKeepsTheLastBytes(t *testing.T) {
	w := &tailWriter{max: 4}
	_, _ = w.Write([]byte("abcd"))
	if got := w.String(); got != "abcd" {
		t.Errorf("got %q after writing max bytes, want them all", got)
	}
	_, _ = w.Write([]byte("ef"))
	if got := w.String(); got != "cdef" {
		t.Errorf("got %q, want the last 4 bytes", got)
	}
}

func TestTagArgs(t *testing.T) {
	p := &schemataPreparer{dealer: &MutantExecutorDealer{}}
	if got := p.tagArgs(); got != nil {
		t.Errorf("no tags: got %q", got)
	}
	p.dealer.buildTags = "a,b"
	if got := p.tagArgs(); !slices.Equal(got, []string{"-tags", "a,b"}) {
		t.Errorf("got %q", got)
	}
}

func TestSchemataInLoopControl(t *testing.T) {
	src := `package a

func F(n int) int {
	c := 0
	for i := 0; i < n; i++ {
		c = c + i
	}
	for n > 0 {
		n = n - 1
	}
	return c
}
`
	sf, _ := schemataFixture(t, src, mutator.ArithmeticBase, token.ADD)
	fn := sf.enclosingFunc(strings.Index(src, "c + i"))
	if fn == nil {
		t.Fatal("no function encloses the body")
	}
	at := func(s string) int { return strings.Index(src, s) }
	cases := map[string]struct {
		off  int
		want bool
	}{
		"condition start": {at("i < n"), true},
		"condition end":   {at("< n;") + len("< n") - 1, true},
		"post statement":  {at("i++"), true},
		"after the post":  {at("++ {") + 3, false},
		"init statement":  {at("i := 0"), false},
		"loop body":       {at("c + i"), false},
		"bare condition":  {at("n > 0"), true},
		"bare body":       {at("n - 1"), false},
		"outside a loop":  {at("return c"), false},
	}
	for name, tc := range cases {
		if got := sf.inLoopControl(fn.body, tc.off); got != tc.want {
			t.Errorf("%s (offset %d): got %v, want %v", name, tc.off, got, tc.want)
		}
	}
}

func TestSchemataSetOrderRunsLongRunsFirst(t *testing.T) {
	mk := func(s mutator.Status) *TokenMutator {
		m := &TokenMutator{}
		m.SetStatus(s)

		return m
	}
	loop, body, fallback, decided, uncovered := mk(mutator.Runnable), mk(mutator.Runnable), mk(mutator.Runnable), mk(mutator.Runnable), mk(mutator.NotCovered)
	set := &schemataSet{
		ready: map[*TokenMutator]*schemataReady{
			loop: {sm: &schemataMutant{inLoopControl: true}},
			body: {sm: &schemataMutant{}},
		},
		decided: map[*TokenMutator]mutator.Status{decided: mutator.NotViable},
	}
	got := set.order([]mutator.Mutator{uncovered, decided, body, fallback, loop})
	want := []mutator.Mutator{loop, fallback, body, uncovered, decided}
	if !slices.Equal(got, want) {
		t.Errorf("got the order %v, want %v", got, want)
	}
	if n := runnable([]mutator.Mutator{uncovered, loop, body}); n != 2 {
		t.Errorf("runnable counted %d, want 2", n)
	}
}

func TestSchemataEnclosingFuncHoldsATokenRightAfterTheBrace(t *testing.T) {
	src := "package a\n\nfunc F(x int) int {return x+1}\n"
	sf, _ := schemataFixture(t, src, mutator.ArithmeticBase, token.ADD)
	if fn := sf.enclosingFunc(strings.Index(src, "{") + 1); fn == nil {
		t.Error("the token right after the opening brace has no enclosing function")
	}
	if fn := sf.enclosingFunc(strings.Index(src, "{")); fn != nil {
		t.Error("the opening brace itself is inside the function")
	}
}
