# Buf

> `buf` is a high-performance `protoc` replacement.

## Installation

`make proto` needs only Go: it builds `buf` and the plugins with the versions that
`generate.sh` names into `bin/proto`.

## Usage
`make proto` in `norca/` generates every `*.pb.go` with `generate.sh` and the configuration in this
directory. The protos of the built-in autoscaler (`norca/autoscaler`) have a configuration and
plugins of their own, `buf.autoscaler.yaml` and `buf.gen.autoscaler.yaml`. The workflow
`.github/workflows/generated.yml` generates the files again and compares them.

A new version of a plugin is set in `generate.sh`, and all files are generated with it in the same
commit.

## Why use `buf` instead of `protoc`?

Buf is a user-friendly tool to work with Protobuf that outperforms `protoc` in every conceivable way.
It was written by the author(s) of [`prototool`](https://github.com/uber/prototool), another tool
that made generating Protobuf easier, but which is now deprecated in favor of `buf`. Buf also does
linting and breaking-change detection.
