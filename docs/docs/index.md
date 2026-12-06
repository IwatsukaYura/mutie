![Mutie, the mascot](assets/images/mutie.svg){ align=right width=200 }

# Welcome to Mutie

Mutie is a fast mutation testing tool for Go. It helps validate the test suite, aids the TDD process and can be used as
a CI quality gate.

Mutie compiles all the mutants of a package into a single test binary (_mutant schemata_), so it builds each package
once instead of once per mutant, and reports the same verdicts `go test` would.

Mutie is a fork of [Gremlins](https://github.com/go-gremlins/gremlins).

[//]: # (@formatter:off)
!!! warning
    Mutie is still in its 0.x.x release, which, as per SemVer, doesn't guarantee backward compatibility. What this 
    means for Mutie is that configuration flags and/or configuration files can change among minor releases. This may
    be important if you use Mutie in automated builds, for example in _continuous integration_ pipelines.

[//]: # (@formatter:on)

## What is Mutation Testing

Code coverage is unreliable as a measure of test quality. It is too easy to have tests that exercise a piece of code but
don't test anything at all. Mutation testing works by mutating the code exercised by the tests and verifying if the
mutation is caught by the test suite. Imagine mutants sneaking into your code and messing around: will your test suite
catch their damage?

## Features

- Discovers mutant candidates and tests them
- Builds each package once for all its mutants (mutant schemata)
- Only tests mutants covered by tests
- Can test mutants only in PR changes
- Supports eleven mutant types
- Yaml-based configuration
- Can run as quality gate on CI
