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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/tools/go/packages"

	"github.com/IwatsukaYura/mutie/internal/log"
	"github.com/IwatsukaYura/mutie/internal/mutator"
)

// The go subcommands schemata runs.
const (
	goTest = "test"
	goVet  = "vet"
)

// schemataPkg is a package holding schemata mutants.
type schemataPkg struct {
	names      schemataNames
	importPath string
	dir        string
	name       string
	files      map[string]*schemataFile
	mutants    []*schemataMutant
}

// schemataBinary is the schemata test binary of a package.
type schemataBinary struct {
	err     error // why the binary cannot be used
	path    string
	dir     string
	noTests bool
}

// schemataSet is the outcome of preparing the schemata of a run.
type schemataSet struct {
	ready   map[*TokenMutator]*schemataReady
	decided map[*TokenMutator]mutator.Status
	env     []string
}

// schemataReady is a mutant whose binaries are built and verified.
type schemataReady struct {
	sm      *schemataMutant
	run     testRun
	bins    []*schemataBinary
	timeout time.Duration
}

// schemataPreparer prepares the schemata of a run. Its methods are called from
// one goroutine.
type schemataPreparer struct {
	exec     execContext
	pkgs     map[string]*schemataPkg
	files    map[string]*schemataFile
	bins     map[string]*schemataBinary
	dealer   *MutantExecutorDealer
	rootDir  string // absolute module root
	callDir  string // absolute directory mutie runs in
	workDir  string
	goroot   string
	vetFlags []string
	mutants  []*schemataMutant
	nextID   int
}

// Prepare builds the schemata binaries of mutants, so the executors can test
// those it covers without building anything, and returns the mutants in the
// order to test them. It never fails: a mutant it cannot prepare is tested
// one go test run at a time.
func (m *MutantExecutorDealer) Prepare(ctx context.Context, mutants []mutator.Mutator) []mutator.Mutator {
	if !m.schemataOn || m.dryRun || m.integrationMode {
		return mutants
	}
	start := time.Now()
	p, err := m.newSchemataPreparer()
	if err != nil {
		log.Infof("mutant schemata disabled: %v\n", err)

		return mutants
	}
	set := p.prepare(ctx, mutants)
	m.schemata = set
	total := runnable(mutants)
	log.Infof("Mutant schemata ready in %s: %d mutants to run from test binaries, %d not viable, %d to test with go test\n",
		time.Since(start).Round(time.Millisecond), len(set.ready), len(set.decided), total-len(set.ready)-len(set.decided)) //nomutant:arithmetic-base only what is logged

	return set.order(mutants)
}

// order sorts the mutants so the longest runs start first and the run ends
// sooner: a mutant in a loop's control may loop until its timeout, and one
// outside the schemata builds a test binary of its own. The verdicts do not
// depend on the order.
func (set *schemataSet) order(mutants []mutator.Mutator) []mutator.Mutator {
	rank := func(mut mutator.Mutator) int {
		tm, _ := mut.(*TokenMutator)
		switch {
		case !schemataEligibleStatus(mut.Status()):
			return 3
		case set.ready[tm] != nil && set.ready[tm].sm.inLoopControl:
			return 0
		case set.ready[tm] != nil:
			return 2
		case tm != nil && hasKey(set.decided, tm):
			return 3
		default:
			return 1
		}
	}
	ordered := slices.Clone(mutants)
	slices.SortStableFunc(ordered, func(a, b mutator.Mutator) int { return rank(a) - rank(b) })

	return ordered
}

func hasKey[K comparable, V any](m map[K]V, k K) bool {
	_, ok := m[k]

	return ok
}

func runnable(mutants []mutator.Mutator) int {
	n := 0
	for _, mut := range mutants {
		if schemataEligibleStatus(mut.Status()) {
			n++
		}
	}

	return n
}

func (m *MutantExecutorDealer) newSchemataPreparer() (*schemataPreparer, error) {
	rootDir, err := filepath.Abs(m.mod.Root)
	if err != nil {
		return nil, err
	}
	workDir, err := os.MkdirTemp(m.wdDealer.WorkDir(), "schemata-")
	if err != nil {
		return nil, err
	}

	return &schemataPreparer{
		dealer:  m,
		exec:    m.execContext,
		rootDir: rootDir,
		callDir: filepath.Join(rootDir, m.mod.CallingDir),
		workDir: workDir,
		pkgs:    make(map[string]*schemataPkg),
		files:   make(map[string]*schemataFile),
		bins:    make(map[string]*schemataBinary),
	}, nil
}

func (p *schemataPreparer) prepare(ctx context.Context, mutants []mutator.Mutator) *schemataSet {
	set := &schemataSet{
		ready:   make(map[*TokenMutator]*schemataReady),
		decided: make(map[*TokenMutator]mutator.Status),
	}
	for _, mut := range mutants {
		tm, ok := mut.(*TokenMutator)
		if !ok || !schemataEligibleStatus(mut.Status()) {
			continue
		}
		if err := p.add(tm); err != nil && (os.Getenv("MUTIE_SCHEMATA_DEBUG") != "" || !errors.Is(err, errIneligible)) { //nomutant:conditionals-negation only what is logged
			log.Infof("mutant schemata: %v\n", err)
		}
	}
	if len(p.mutants) == 0 {
		return set
	}
	if err := p.goEnv(ctx); err != nil {
		log.Infof("mutant schemata disabled: %v\n", err)

		return set
	}

	notViable := make(map[*schemataMutant]bool)
	phase := p.phases()
	p.typeCheck(ctx, notViable)
	phase("type-check")

	runs := make(map[*schemataMutant]testRun)
	needed := make(map[string]bool)
	for _, sm := range p.mutants {
		if notViable[sm] || p.pkgs[sm.mut.Pkg()] == nil {
			continue
		}
		run := p.selection(sm)
		runs[sm] = run
		for _, pkg := range run.pkgs {
			needed[pkg] = true
		}
	}
	overlay, err := p.writeOverlay(func(sm *schemataMutant) bool { return !notViable[sm] }, true, "build")
	if err != nil {
		log.Infof("mutant schemata disabled: %v\n", err)

		return set
	}

	// A copy that fails vet still compiles, so the binaries are built while vet
	// runs; its mutant is just never run. vet alone changes p.pkgs meanwhile.
	vetFailed := make(map[*schemataMutant]bool)
	var wg sync.WaitGroup
	wg.Go(func() {
		p.vet(ctx, notViable, vetFailed)
	})
	pkgs := make([]string, 0, len(needed))
	for ip := range needed {
		pkgs = append(pkgs, ip)
	}
	sort.Strings(pkgs)
	p.build(ctx, overlay, pkgs, "")
	phase("build")
	failed := p.verify(ctx, pkgs)
	phase("verify")
	wg.Wait()
	if len(failed) > 0 {
		p.retryWrapped(ctx, failed, func(sm *schemataMutant) bool { return !notViable[sm] })
		phase("build and verify with wrapped copies")
	}
	for sm := range vetFailed {
		notViable[sm] = true
	}
	for sm := range notViable {
		set.decided[sm.mut] = mutator.NotViable
		delete(runs, sm)
	}
	for sm := range runs {
		if p.pkgs[sm.mut.Pkg()] == nil {
			delete(runs, sm)
		}
	}

	set.env = p.env()
	for sm, run := range runs {
		r := &schemataReady{sm: sm, run: run}
		usable := true
		for _, pkg := range run.pkgs {
			b := p.bins[pkg]
			if b == nil || b.err != nil {
				usable = false

				break
			}
			r.bins = append(r.bins, b)
		}
		if !usable {
			continue
		}
		// The timeout go test runs get, so a slow mutant times out as it would
		// there: a timed-out mutant counts for neither side of the efficacy.
		r.timeout = p.dealer.testExecutionTime
		set.ready[sm.mut] = r
	}

	return set
}

// phases returns a function that logs, when MUTIE_SCHEMATA_DEBUG is set,
// how long the phase it names took.
func (p *schemataPreparer) phases() func(string) {
	debug := os.Getenv("MUTIE_SCHEMATA_DEBUG") != "" //nomutant:conditionals-negation only what is logged
	last := time.Now()

	return func(name string) {
		if debug {
			log.Infof("mutant schemata: %s took %s\n", name, time.Since(last).Round(time.Millisecond))
		}
		last = time.Now()
	}
}

// add registers tm for schemata.
func (p *schemataPreparer) add(tm *TokenMutator) error {
	path := filepath.Join(p.callDir, tm.Position().Filename)
	sf, ok := p.files[path]
	if !ok {
		var err error
		sf, err = loadSchemataFile(path)
		p.files[path] = sf
		if err != nil {
			return err
		}
	}
	if sf == nil || !sf.supported() {
		return errIneligible
	}
	pkg, ok := p.pkgs[tm.Pkg()]
	if !ok {
		dir := filepath.Dir(path)
		names, err := newSchemataNames(dir)
		if err != nil {
			return err
		}
		pkg = &schemataPkg{
			importPath: tm.Pkg(),
			dir:        dir,
			name:       sf.ast.Name.Name,
			names:      names,
			files:      make(map[string]*schemataFile),
		}
		p.pkgs[tm.Pkg()] = pkg
	}
	if pkg.dir != filepath.Dir(path) || pkg.name != sf.ast.Name.Name {
		return fmt.Errorf("%s: package %s spans directories or names: %w", tm.Position(), tm.Pkg(), errIneligible)
	}
	sm, err := sf.add(tm, mutatorTokenOffset(tm), p.nextID+1)
	if err != nil {
		return err
	}
	p.nextID++
	pkg.files[path] = sf
	pkg.mutants = append(pkg.mutants, sm)
	p.mutants = append(p.mutants, sm)

	return nil
}

// drop gives up on the schemata of pkg: its mutants are tested one go test run
// at a time.
func (p *schemataPreparer) drop(pkg *schemataPkg, why string) {
	if _, ok := p.pkgs[pkg.importPath]; !ok {
		return
	}
	log.Infof("mutant schemata: testing the mutants of %s one at a time: %s\n", pkg.importPath, why)
	delete(p.pkgs, pkg.importPath)
}

// goEnv reads what the go command will run the tests with: the GOROOT whose
// bin it puts first in the PATH of a test, and the vet checks go test runs.
func (p *schemataPreparer) goEnv(ctx context.Context) error {
	out, err := p.goCmd(ctx, p.callDir, "env", "GOROOT")
	if err != nil {
		return err
	}
	p.goroot = strings.TrimSpace(string(out))

	flags, err := p.testVetFlags(ctx)
	if err != nil {
		return err
	}
	p.vetFlags = flags

	return nil
}

// testVetFlags returns the vet checks go test runs, read from the commands it
// prints: they vary with the go version. -a makes it print the vet command
// even when the result is cached.
func (p *schemataPreparer) testVetFlags(ctx context.Context) ([]string, error) {
	pkgs := p.sortedPkgs()
	if len(pkgs) == 0 {
		return nil, errors.New("no package to read them from")
	}
	args := []string{goTest, "-n", "-a", "-c", "-o", filepath.Join(p.workDir, "vetflags.test")}
	args = append(args, p.tagArgs()...)
	args = append(args, pkgs[0].importPath)
	out, err := p.goCmd(ctx, p.callDir, args...)
	if err != nil {
		return nil, fmt.Errorf("reading go test's vet checks: %w", err)
	}

	return parseTestVetFlags(out)
}

// parseTestVetFlags finds, in the output of go test -n, the vet command run on
// a package under test (not one run on a dependency only for its facts) and
// returns its flags.
func parseTestVetFlags(out []byte) ([]string, error) {
	tested := make(map[string]bool) // vet.cfg paths of packages under test
	var cfg string
	for line := range strings.Lines(string(out)) {
		line = strings.TrimRight(line, "\r\n")
		if cfg != "" {
			switch {
			case line == "EOF":
				cfg = ""
			case strings.Contains(line, `"VetxOnly": false`):
				tested[cfg] = true
			}

			continue
		}
		if rest, ok := strings.CutPrefix(line, "cat >"); ok {
			if path, _, ok := strings.Cut(rest, " << "); ok && strings.HasSuffix(path, "vet.cfg") {
				cfg = path
			}

			continue
		}
		fields, err := splitCmdLine(line)
		if err != nil {
			// Not a command line, but text such as the body of a file
			// go test writes; a vet command always splits.
			continue
		}
		if len(fields) < 2 || !tested[fields[len(fields)-1]] {
			continue
		}
		for i, f := range fields {
			// go test -n prints the vet path of the OS it runs on.
			base := f[strings.LastIndexAny(f, `/\`)+1:]
			if base != goVet && base != goVet+".exe" {
				continue
			}
			var flags []string
			for _, fl := range fields[i+1 : len(fields)-1] {
				if !strings.HasPrefix(fl, "-") {
					return nil, fmt.Errorf("unexpected vet argument %q", fl)
				}
				flags = append(flags, fl)
			}

			return flags, nil
		}
	}

	return nil, errors.New("go test -n printed no vet command for a package under test")
}

// splitCmdLine splits a command line go test -n printed into its arguments.
// The go command quotes, Go-style, every argument that holds a space or a
// character strconv.Quote escapes, such as the backslashes of Windows paths.
func splitCmdLine(line string) ([]string, error) {
	var fields []string
	// Each turn cuts what it read off the rest of the line, so no mutant
	// of this loop can append to fields without end.
	for rest := strings.TrimLeft(line, " \t"); rest != ""; rest = strings.TrimLeft(rest, " \t") {
		if rest[0] != '"' {
			end := strings.IndexAny(rest, " \t")
			if end < 0 { //nomutant:conditionals-boundary the argument starts with a character that is no separator
				end = len(rest)
			}
			fields = append(fields, rest[:end])
			rest = rest[end:]

			continue
		}
		end := 1
		for end < len(rest) && rest[end] != '"' {
			if rest[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(rest) {
			return nil, fmt.Errorf("unterminated quoted argument in %q", line)
		}
		quoted := rest[:end+1]
		arg, err := strconv.Unquote(quoted)
		if err != nil {
			return nil, fmt.Errorf("malformed quoted argument in %q: %w", line, err)
		}
		fields = append(fields, arg)
		rest = rest[len(quoted):]
	}

	return fields, nil
}

func (p *schemataPreparer) tagArgs() []string {
	if p.dealer.buildTags == "" {
		return nil
	}

	return []string{"-tags", p.dealer.buildTags}
}

func (p *schemataPreparer) sortedPkgs() []*schemataPkg {
	pkgs := make([]*schemataPkg, 0, len(p.pkgs))
	for _, pkg := range p.pkgs {
		pkgs = append(pkgs, pkg)
	}
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].importPath < pkgs[j].importPath })

	return pkgs
}

// rendered is a package's files rendered for a pass: what each overlaid path
// holds, and where its copies are.
type rendered struct {
	content map[string][]byte       // by original path
	regions map[string][]copyRegion // by original path
	pkgOf   map[string]*schemataPkg // by original path
}

func (p *schemataPreparer) render(active func(*schemataMutant) bool, lineDirectives bool) rendered {
	r := rendered{
		content: make(map[string][]byte),
		regions: make(map[string][]copyRegion),
		pkgOf:   make(map[string]*schemataPkg),
	}
	for _, pkg := range p.sortedPkgs() {
		hasCopies := false
		for path, sf := range pkg.files {
			content, regions := sf.render(pkg.names, active, lineDirectives)
			if len(regions) == 0 {
				continue
			}
			hasCopies = true
			r.content[path] = content
			r.regions[path] = regions
			r.pkgOf[path] = pkg
		}
		if !hasCopies {
			continue
		}
		gen := filepath.Join(pkg.dir, "zz_mutie_schemata_"+pkg.names.active+".go")
		r.content[gen] = schemataSource(pkg.name, pkg.names)
		r.pkgOf[gen] = pkg
	}

	return r
}

// writeOverlay renders the schemata and writes them with a go command overlay
// file into the directory named kind, returning the overlay's path.
func (p *schemataPreparer) writeOverlay(active func(*schemataMutant) bool, lineDirectives bool, kind string) (string, error) {
	r := p.render(active, lineDirectives)
	_, path, err := p.writeRendered(r, kind)

	return path, err
}

// writeRendered writes r into the directory named kind and returns the map of
// written paths to original paths and the overlay file's path.
func (p *schemataPreparer) writeRendered(r rendered, kind string) (map[string]string, string, error) {
	dir := filepath.Join(p.workDir, kind)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", err
	}
	replace := make(map[string]string, len(r.content))
	written := make(map[string]string, len(r.content))
	i := 0
	paths := make([]string, 0, len(r.content))
	for path := range r.content {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		sub := filepath.Join(dir, strconv.Itoa(i))
		i++ //nomutant:increment-decrement the directories stay distinct
		if err := os.MkdirAll(sub, 0o700); err != nil {
			return nil, "", err
		}
		dst := filepath.Join(sub, filepath.Base(path))
		if err := os.WriteFile(dst, r.content[path], 0o600); err != nil {
			return nil, "", err
		}
		replace[path] = dst
		written[dst] = path
	}
	overlay, err := writeOverlay(dir, replace)

	return written, overlay, err
}

// locate finds the copy at line:col of the rendered file path, which may be the
// original path or the path it was written to.
func (r rendered) locate(written map[string]string, path string, line, col int) (*schemataMutant, *schemataPkg, bool) {
	if orig, ok := written[path]; ok {
		path = orig
	}
	content, ok := r.content[path]
	if !ok {
		return nil, nil, false
	}
	off, ok := lineColOffset(content, line, col)
	if !ok {
		return nil, r.pkgOf[path], false
	}

	return r.at(path, off)
}

func (r rendered) at(path string, off int) (*schemataMutant, *schemataPkg, bool) {
	for _, reg := range r.regions[path] {
		if off >= reg.start && off < reg.end {
			return reg.mutant, r.pkgOf[path], true
		}
	}

	return nil, r.pkgOf[path], false
}

// lineColOffset converts a 1-based line and byte column into an offset.
func lineColOffset(content []byte, line, col int) (int, bool) {
	if line < 1 || col < 1 {
		return 0, false
	}
	off := 0
	for l := 1; l < line; l++ {
		i := bytes.IndexByte(content[off:], '\n')
		if i < 0 {
			return 0, false
		}
		off += i + 1
	}
	off += col - 1
	if off > len(content) {
		return 0, false
	}

	return off, true
}

// typeCheck marks not viable the mutants whose copy does not type-check, as the
// compiler would reject them. A package with any other error is dropped.
func (p *schemataPreparer) typeCheck(ctx context.Context, notViable map[*schemataMutant]bool) {
	r := p.render(func(*schemataMutant) bool { return true }, false)
	paths := make([]string, 0, len(p.pkgs))
	for _, pkg := range p.sortedPkgs() {
		paths = append(paths, pkg.importPath)
	}
	cfg := &packages.Config{
		Context: ctx,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedImports |
			packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo,
		Dir:        p.callDir,
		Tests:      true,
		BuildFlags: p.tagArgs(),
		Overlay:    r.content,
		Fset:       token.NewFileSet(),
	}
	loaded, err := packages.Load(cfg, paths...)
	if err != nil {
		for _, pkg := range p.sortedPkgs() {
			p.drop(pkg, fmt.Sprintf("type-checking failed: %v", err))
		}

		return
	}
	for _, lp := range loaded {
		pkg, ok := p.pkgs[lp.PkgPath]
		if !ok {
			pkg, ok = p.pkgs[strings.TrimSuffix(lp.PkgPath, "_test")]
		}
		for _, e := range lp.Errors {
			// go list compiles the packages for their export data, and a
			// copy that does not compile fails that: the type errors say which.
			if e.Kind == packages.TypeError || (e.Kind == packages.ListError && strings.HasPrefix(e.Msg, "# ")) {
				continue
			}
			if ok {
				p.drop(pkg, fmt.Sprintf("loading failed: %s", e))
			}
		}
		if ok && lp.Types == nil {
			p.drop(pkg, "type-checking produced no types")
		}
		for _, te := range lp.TypeErrors {
			pos := te.Fset.PositionFor(te.Pos, false)
			sm, owner, found := r.at(pos.Filename, pos.Offset)
			switch {
			case found && sm != nil:
				notViable[sm] = true
			case owner != nil:
				p.drop(owner, fmt.Sprintf("type error outside the mutated copies: %s", te))
			case ok:
				p.drop(pkg, fmt.Sprintf("type error: %s", te))
			}
		}
	}
}

// vetDiagnostic is a diagnostic of go vet -json.
type vetDiagnostic struct {
	Posn    string `json:"posn"`
	Message string `json:"message"`
}

// vet marks not viable the mutants whose copy fails the vet checks go test runs,
// since go test reports those as a build failure. It checks the copies of the
// mutants without typeErrors.
func (p *schemataPreparer) vet(ctx context.Context, typeErrors, notViable map[*schemataMutant]bool) {
	if len(p.pkgs) == 0 {
		return
	}
	r := p.render(func(sm *schemataMutant) bool { return !typeErrors[sm] }, false)
	written, overlay, err := p.writeRendered(r, "vet")
	if err != nil {
		for _, pkg := range p.sortedPkgs() {
			p.drop(pkg, err.Error())
		}

		return
	}
	var pkgs []string
	for _, pkg := range p.sortedPkgs() {
		pkgs = append(pkgs, pkg.importPath)
	}
	out, err := p.vetRun(ctx, overlay, pkgs)
	if err != nil && len(pkgs) > 1 {
		// Find the package that failed, keeping the others.
		for _, ip := range pkgs {
			one, err := p.vetRun(ctx, overlay, []string{ip})
			if err != nil {
				p.drop(p.pkgs[ip], fmt.Sprintf("go vet failed: %v", err))

				continue
			}
			p.markVet(r, written, one, notViable)
		}

		return
	}
	if err != nil {
		p.drop(p.pkgs[pkgs[0]], fmt.Sprintf("go vet failed: %v", err))

		return
	}
	p.markVet(r, written, out, notViable)
}

func (p *schemataPreparer) vetRun(ctx context.Context, overlay string, pkgs []string) ([]byte, error) {
	args := []string{goVet, "-json", "-overlay", overlay}
	args = append(args, p.tagArgs()...)
	args = append(args, p.vetFlags...)
	args = append(args, pkgs...)

	return p.goCmd(ctx, p.callDir, args...)
}

func (p *schemataPreparer) markVet(r rendered, written map[string]string, out []byte, notViable map[*schemataMutant]bool) {
	diags, err := parseVetJSON(out)
	if err != nil {
		for _, pkg := range p.sortedPkgs() {
			p.drop(pkg, err.Error())
		}

		return
	}
	for pkgID, d := range diags {
		for _, diag := range d {
			path, line, col, ok := splitPosn(diag.Posn)
			if !ok {
				p.dropByID(pkgID, fmt.Sprintf("unreadable vet position %q", diag.Posn))

				continue
			}
			if !filepath.IsAbs(path) {
				path = filepath.Join(p.callDir, path)
			}
			sm, owner, found := r.locate(written, path, line, col)
			switch {
			case found && sm != nil:
				notViable[sm] = true
			case owner != nil:
				p.drop(owner, fmt.Sprintf("vet diagnostic outside the mutated copies: %s: %s", diag.Posn, diag.Message))
			default:
				p.dropByID(pkgID, fmt.Sprintf("vet diagnostic: %s: %s", diag.Posn, diag.Message))
			}
		}
	}
}

// dropByID drops the package go vet names id, as in "p", "p [p.test]" or
// "p_test [p.test]".
func (p *schemataPreparer) dropByID(id, why string) {
	ip, _, _ := strings.Cut(id, " ")
	if pkg, ok := p.pkgs[ip]; ok {
		p.drop(pkg, why)
	}
	if pkg, ok := p.pkgs[strings.TrimSuffix(ip, "_test")]; ok {
		p.drop(pkg, why)
	}
}

// parseVetJSON reads the output of go vet -json: a JSON object per package,
// between comment lines, mapping analyzers to diagnostics or an error.
func parseVetJSON(out []byte) (map[string][]vetDiagnostic, error) {
	var buf bytes.Buffer
	for line := range bytes.Lines(out) {
		if bytes.HasPrefix(line, []byte("#")) {
			continue
		}
		buf.Write(line)
	}
	diags := make(map[string][]vetDiagnostic)
	dec := json.NewDecoder(&buf)
	for {
		var obj map[string]map[string]json.RawMessage
		err := dec.Decode(&obj)
		if errors.Is(err, io.EOF) {
			return diags, nil
		}
		if err != nil {
			return nil, fmt.Errorf("unreadable go vet output: %w", err)
		}
		for pkg, analyzers := range obj {
			for name, raw := range analyzers {
				var list []vetDiagnostic
				if err := json.Unmarshal(raw, &list); err != nil {
					var failed struct {
						Error string `json:"error"`
					}
					if json.Unmarshal(raw, &failed) == nil && failed.Error != "" {
						return nil, fmt.Errorf("go vet %s failed on %s: %s", name, pkg, failed.Error)
					}

					return nil, fmt.Errorf("unreadable go vet output for %s: %w", pkg, err)
				}
				diags[pkg] = append(diags[pkg], list...)
			}
		}
	}
}

// splitPosn splits "path:line:col".
func splitPosn(posn string) (string, int, int, bool) {
	i := strings.LastIndexByte(posn, ':')
	if i < 0 { //nomutant:conditionals-boundary a position starting with a colon has no line either
		return "", 0, 0, false
	}
	col, err := strconv.Atoi(posn[i+1:])
	if err != nil {
		return "", 0, 0, false
	}
	rest := posn[:i]
	j := strings.LastIndexByte(rest, ':')
	if j < 0 { //nomutant:conditionals-boundary go vet positions always carry a path
		return "", 0, 0, false
	}
	line, err := strconv.Atoi(rest[j+1:])
	if err != nil {
		return "", 0, 0, false
	}

	return rest[:j], line, col, true
}

// selection is what go test would run for sm: its package's tests, or the
// selected ones.
func (p *schemataPreparer) selection(sm *schemataMutant) testRun {
	ex := &mutantExecutor{
		mutant:          sm.mut,
		dependents:      p.dealer.dependents,
		testMap:         p.dealer.testMap,
		integrationMode: p.dealer.integrationMode,
	}

	return ex.selectTests(sm.mut.Pkg())
}

// build compiles the schemata test binary of every needed package.
func (p *schemataPreparer) build(ctx context.Context, overlay string, pkgs []string, variant string) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, max(1, runtime.NumCPU()/2)) //nomutant:arithmetic-base only how many builds run at once
	for i, ip := range pkgs {
		bin := &schemataBinary{path: filepath.Join(p.workDir, "bin", strconv.Itoa(i)+variant+".test")}
		p.bins[ip] = bin
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			err := p.buildOne(ctx, overlay, ip, bin)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				bin.err = err
				log.Infof("mutant schemata: cannot build the tests of %s: %v\n", ip, err)
			}
		})
	}
	wg.Wait()
}

// retryWrapped builds again, with every copy wrapped in a function literal,
// the binaries in failed, which did not pass verify, and verifies them again.
// Copies inline grow the stack frames, which a deeply recursive test can
// overflow; wrapped, they leave them as they are.
func (p *schemataPreparer) retryWrapped(ctx context.Context, failed []string, active func(*schemataMutant) bool) {
	for _, pkg := range p.pkgs {
		for _, sf := range pkg.files {
			sf.wrap = true
		}
	}
	overlay, err := p.writeOverlay(active, true, "build-wrapped")
	if err != nil {
		log.Infof("mutant schemata: %v\n", err)

		return
	}
	log.Infof("mutant schemata: building the tests of %s again with the copies wrapped\n", strings.Join(failed, ", "))
	p.build(ctx, overlay, failed, "-wrapped")
	p.verify(ctx, failed)
}

func (p *schemataPreparer) buildOne(ctx context.Context, overlay, ip string, bin *schemataBinary) error {
	out, err := p.goCmd(ctx, p.callDir, "list", "-f", "{{.Dir}}", ip)
	if err != nil {
		return err
	}
	bin.dir = strings.TrimSpace(string(out))
	args := []string{goTest, "-c", "-vet=off", "-overlay", overlay, "-o", bin.path}
	args = append(args, p.tagArgs()...)
	args = append(args, ip)
	if _, err := p.goCmd(ctx, p.callDir, args...); err != nil {
		return err
	}
	if _, err := os.Stat(bin.path); errors.Is(err, os.ErrNotExist) {
		bin.noTests = true
	} else if err != nil {
		return err
	}

	return nil
}

// verify runs the binaries of pkgs with no mutant active, then with the
// neutral copies active: a suite must pass both times, as the original's does,
// or its binary is not used. It returns the packages whose suite failed.
func (p *schemataPreparer) verify(ctx context.Context, pkgs []string) []string {
	var mu sync.Mutex
	var failed []string
	var wg sync.WaitGroup
	slots := make(chan struct{}, max(1, runtime.NumCPU()))
	env := p.env()
	for _, ip := range pkgs {
		bin := p.bins[ip]
		if bin.err != nil || bin.noTests {
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if p.verifyOne(ctx, bin, env) != nil {
				mu.Lock()
				failed = append(failed, ip)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	sort.Strings(failed)

	// Suites that start processes of their own can fail under the load of
	// all the others at once. A suite that passes alone proves its binary
	// right, so each failure is verified again, one at a time.
	var still []string
	for _, ip := range failed {
		bin := p.bins[ip]
		err := p.verifyOne(ctx, bin, env)
		if err == nil {
			continue
		}
		bin.err = err
		msg := err.Error()
		if os.Getenv("MUTIE_SCHEMATA_DEBUG") == "" {
			msg, _, _ = strings.Cut(msg, "\n")
		}
		log.Infof("mutant schemata: not using the tests of %s: %s\n", ip, msg)
		still = append(still, ip)
	}

	return still
}

func (p *schemataPreparer) verifyOne(ctx context.Context, bin *schemataBinary, env []string) error {
	status, detail := p.dealer.runBinary(ctx, bin, env, 0, nil, p.dealer.testExecutionTime)
	if status != mutator.Lived {
		return fmt.Errorf("its tests do not pass with no mutant active: %s %s", status, detail)
	}
	status, detail = p.dealer.runBinary(ctx, bin, env, schemataNeutral, nil, p.dealer.testExecutionTime)
	if status != mutator.Lived {
		return fmt.Errorf("its tests tell the copies of the bodies from the originals: %s %s", status, detail)
	}

	return nil
}

// env is the environment go test gives a test binary: mutie's own, with
// GOTMPDIR as mutie sets it for go test and GOROOT/bin first in PATH.
// GOROOT is the go command's own too: a go command that switched to another
// toolchain sets it, so a GOROOT left from the environment would pair the
// toolchain's go with the compiler of another version.
func (p *schemataPreparer) env() []string {
	env := append([]string(nil), os.Environ()...)
	env = append(env, "GOTMPDIR="+p.dealer.wdDealer.WorkDir())
	if p.goroot != "" {
		env = append(env, "GOROOT="+p.goroot)
		bin := filepath.Join(p.goroot, "bin")
		if path := os.Getenv("PATH"); path != "" {
			env = append(env, "PATH="+bin+string(os.PathListSeparator)+path)
		} else {
			env = append(env, "PATH="+bin)
		}
	}

	return env
}

// goCmd runs the go command in dir and returns its standard output, or an
// error carrying its standard error.
func (p *schemataPreparer) goCmd(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := p.exec(ctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOTMPDIR="+p.dealer.wdDealer.WorkDir(), "PWD="+dir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 2000 {
			msg = msg[:2000] + "..."
		}

		return stdout.Bytes(), fmt.Errorf("go %s: %w: %s", args[0], err, msg)
	}
	// go vet -json writes its diagnostics, and go test -n its commands, to
	// standard error.
	if args[0] == goVet || (len(args) > 1 && args[1] == "-n") {
		return append(stdout.Bytes(), stderr.Bytes()...), nil
	}

	return stdout.Bytes(), nil
}
