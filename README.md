<p align="center"><img alt="Mutie, the mascot" src="docs/docs/assets/images/mutie.svg" width="200"></p>
<h1 align="center">Mutie</h1>
<p align="center">A fast mutation testing tool for Go</p>

[![CI](https://img.shields.io/github/actions/workflow/status/IwatsukaYura/mutie/ci.yml?logo=github)](https://github.com/IwatsukaYura/mutie/actions/workflows/ci.yml)

Mutie is a mutation testing tool for Go. It helps validate the tests, aids the TDD process and can be used as a CI
quality gate.

Mutie is a fork of [Gremlins](https://github.com/go-gremlins/gremlins). It keeps Gremlins' verdicts and configuration
model, and makes runs faster with _mutant schemata_.

## Why Mutie

A classic run builds and tests the module once per mutant. Mutie compiles all the mutants of a package into a single
test binary and picks the active one at run time, so each package is built once, not once per mutant.

The verdicts stay the ones `go test` gives:

- mutants run with the same timeout, flags and environment `go test` uses;
- line directives keep panics and `runtime.Caller` pointing at the original source;
- mutants that do not compile or fail `go vet` are reported `NOT VIABLE` up front;
- any mutant the schema cannot hold falls back to a `go test -overlay` run of its own.

A test runs every mutant of a fixture module both ways and requires identical verdicts.

### Benchmark

Wall-clock time of a full run against Gremlins at the commit Mutie forked from (10 workers, same machine):

| Module      | Mode             | Gremlins | Mutie  | Speedup   |
|-------------|------------------|---------:|-------:|----------:|
| go-humanize | default          |   69.4 s |  6.8 s | **10.2×** |
| go-humanize | --test-selection |   71.5 s |  7.4 s |      9.6× |
| go-cmp      | default          |  279.9 s | 43.7 s |      6.4× |
| pkg/errors  | default          |    6.7 s |  1.3 s |      5.1× |
| gjson       | --test-selection |  444.9 s | 242.1 s |     1.8× |
| decimal     | --test-selection |  317.6 s | 188.2 s |     1.7× |

Modules with many mutants that never end (`TIMED OUT`) gain less: each of them still has to run until the timeout.

## Quick start

Install with Go:

```shell
go install github.com/IwatsukaYura/mutie/cmd/mutie@latest
```

or download the binary for your OS/ARCH from the [release page](https://github.com/IwatsukaYura/mutie/releases/latest).
Then, from the root of a Go module:

```shell
mutie unleash
```

Mutie reports each mutation as:

- `RUNNABLE`: In _dry-run_ mode, a mutation that can be tested.
- `NOT COVERED`: A mutation not covered by tests; it will not be tested.
- `KILLED`: The mutation has been caught by the test suite.
- `LIVED`: The mutation hasn't been caught by the test suite.
- `TIMED OUT`: The tests timed out while testing the mutation.
- `NOT VIABLE`: The mutation makes the build fail.

Configuration lives in `.mutie.yaml`; environment variables use the `MUTIE_` prefix. See the
[documentation](https://iwatsukayura.github.io/mutie) for every option.

## What is Mutation Testing

Code coverage is unreliable as a measure of test quality. It is too easy to have tests that exercise a piece of code but
don't test anything at all.

_Mutation testing_ works by mutating the code exercised by the tests and verifying if the mutation is caught by
the test suite. Here is a nice [intro to mutation testing](https://pedrorijo.com/blog/intro-mutation/).

## Version

Mutie is in its 0.x.x releases: as per SemVer, configuration flags and files can change between minor releases.

## Acknowledgements

Mutie is built on [Gremlins](https://github.com/go-gremlins/gremlins) by k3rn31 and the Gremlins contributors, which is
itself inspired by [PITest](https://pitest.org/).

## Contributing

See [contributing](docs/CONTRIBUTING.md).

## License

Mutie is licensed under the [Apache 2.0 License](LICENSE), as is Gremlins, from which it is derived.
The documentation, derived from the Gremlins documentation, is licensed
under [CC BY-SA 4.0](http://creativecommons.org/licenses/by-sa/4.0/?ref=chooser-v1).
