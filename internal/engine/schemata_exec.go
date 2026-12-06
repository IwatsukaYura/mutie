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
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/IwatsukaYura/mutie/internal/log"
	"github.com/IwatsukaYura/mutie/internal/mutator"
)

// startSchemata tests the mutant with its schemata binaries, or records the
// status Prepare decided for it. It reports false when the mutant is not in
// the schemata, so it is to be tested with go test.
func (m *mutantExecutor) startSchemata() bool {
	if m.schemata == nil {
		return false
	}
	tm, ok := m.mutant.(*TokenMutator)
	if !ok {
		return false
	}
	status, decided := m.schemata.decided[tm]
	ready := m.schemata.ready[tm]
	if !decided && ready == nil {
		return false
	}

	rootDir, err := filepath.Abs(m.module.Root)
	if err != nil {
		return false
	}
	m.mutant.SetWorkdir(filepath.Join(rootDir, m.module.CallingDir))
	if err := tm.loadSnippets(); err != nil {
		log.Errorf("failed to read the source of the mutation at %s: %v\n", m.mutant.Position(), err)
		m.mutant.SetStatus(mutator.Errored)

		return true
	}
	if decided {
		m.mutant.SetStatus(status)

		return true
	}
	// Prepare's selection recorded the tests run, as selectTests does.
	m.mutant.SetStatus(m.runSchemata(ready))

	return true
}

// runSchemata runs the mutant's tests in its binaries, one package after the
// other, under one deadline, stopping at the first that fails.
func (m *mutantExecutor) runSchemata(ready *schemataReady) mutator.Status {
	deadline := time.Now().Add(ready.timeout)
	for _, bin := range ready.bins {
		if bin.noTests {
			continue
		}
		left := time.Until(deadline)
		if left <= 0 { //nomutant:conditionals-boundary a deadline met to the nanosecond
			return mutator.TimedOut
		}
		status, detail := m.dealer.runBinary(context.Background(), bin, m.schemata.env, ready.sm.id, ready.run.tests, left)
		if status == mutator.Lived {
			continue
		}
		if status == mutator.Errored { //nomutant:conditionals-negation only decides what is logged
			log.Errorf("test run for %s reached no verdict: %s\n", m.mutant.Position(), detail)
		}

		return status
	}

	return mutator.Lived
}

// runBinary runs a schemata test binary as go test runs it, with mutant id
// active and the tests in run selected, and returns the verdict of the run.
func (m *MutantExecutorDealer) runBinary(parent context.Context, bin *schemataBinary, env []string, id int, tests []string, timeout time.Duration) (mutator.Status, string) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	args := []string{
		"-test.paniconexit0",
		"-test.timeout=" + (2*time.Second + timeout).String(), //nomutant:arithmetic-base the context deadline ends the run first
		"-test.count=1",
		"-test.failfast",
	}
	if m.testCPU != 0 {
		args = append(args, "-test.cpu="+strconv.Itoa(m.testCPU))
	}
	if len(tests) > 0 {
		args = append(args, "-test.run=^("+strings.Join(tests, "|")+")$")
	}
	//nolint:gosec // the binary is the one Prepare built
	cmd := exec.CommandContext(ctx, bin.path, args...)
	cmd.Dir = bin.dir
	cmd.Env = slices.Concat(env, []string{"PWD=" + bin.dir, SchemataEnv + "=" + strconv.Itoa(id)})
	out := &outputScanner{}
	tail := &tailWriter{max: 4 << 10}
	cmd.Stdout = io.MultiWriter(out, tail)
	cmd.Stderr = cmd.Stdout
	cmd.WaitDelay = outputDrainGrace
	setupProcessGroup(cmd)

	used, err := run(ctx, cmd, m.testMemoryLimit)
	if used > 0 {
		return mutator.Errored, fmt.Sprintf("ended by --test-memory-limit: it used %d MiB of %d MiB",
			used>>20, m.testMemoryLimit>>20)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return mutator.TimedOut, ""
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if exitErr.ExitCode() < 0 { //nomutant:conditionals-boundary an exit status of 0 is no error
			// go test reports a test binary ended by a signal with no verdict.
			return mutator.Errored, fmt.Sprintf("the test binary was terminated: %v", exitErr)
		}

		return mutator.Killed, "the tests failed; their output ended:\n" + tail.String()
	}
	if err != nil {
		return mutator.Errored, fmt.Sprintf("the test binary could not start: %v", err)
	}

	return mutator.Lived, ""
}

// tailWriter keeps the last max bytes written to it.
type tailWriter struct {
	buf []byte
	max int
	mu  sync.Mutex
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	if over := len(w.buf) - w.max; over > 0 {
		w.buf = append(w.buf[:0], w.buf[over:]...)
	}

	return len(p), nil
}

func (w *tailWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()

	return string(w.buf)
}
