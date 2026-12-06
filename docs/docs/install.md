# Install

Mutie can be installed from the pre-compiled binaries on the release page, or from source.

## Pre compiled binaries

### :material-bash: Linux and macOS

Download the archive for your OS/ARCH from
the [release page](https://github.com/IwatsukaYura/mutie/releases/latest) and _untar_ it.

For example, on GNU/Linux it could be:

```shell
tar -xvf mutie_{{ release.full_version }}_linux_amd64.tar.gz
```

then copy the binary somewhere in `PATH`:

```shell
sudo cp mutie /usr/local/bin
```

### :material-microsoft-windows: Windows

Download the zip archive for your architecture from
the [release page](https://github.com/IwatsukaYura/mutie/releases/latest),
extract it and copy the `.exe` file somewhere in your execution `PATH`.

### :material-tools: mise

With [mise](https://mise.jdx.dev/), you can install Mutie straight from the
release page:

```sh
mise use github:IwatsukaYura/mutie@{{ release.full_version }}
```

## From source

### :fontawesome-brands-golang: Go install

Mutie can be installed with the Go install command. Only the [Go compiler](https://go.dev) is needed.

```sh
go install github.com/IwatsukaYura/mutie/cmd/mutie@latest
```

### :material-ninja: Ninja style

To build Mutie you need the [Go compiler](https://go.dev), `make` and [golangci-lint](https://golangci-lint.run) for
linting. Clone the repository, or download the source tarball from
the [release page](https://github.com/IwatsukaYura/mutie/releases/latest), then:

```sh
make
```

The binary is written to `dist/bin/mutie`; move it to a location of your choice.
