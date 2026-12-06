---
title: GitHub Actions
---

# GitHub Actions

Mutie runs in [GitHub Actions](https://github.com/features/actions) like any Go tool: install it with
`go install`, then run `mutie unleash`.

## Example usage

```yaml
name: mutie

on:
  pull_request:
  push:

jobs:
  mutie:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
      - run: go install github.com/IwatsukaYura/mutie/cmd/mutie@latest
      - run: mutie unleash --test-selection
```

Pin a released version instead of `latest` to keep the results reproducible across runs.

To use Mutie as a quality gate, set the thresholds in `.mutie.yaml` (see [configuration](../configuration.md)): a run
below them exits with a non-zero code and fails the job.
