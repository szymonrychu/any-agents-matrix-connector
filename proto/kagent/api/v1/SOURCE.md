# Source of these proto files

The six files `sessions`, `agents`, `models`, `common`, `runtime` and `agent_identity` come
unchanged from the public kagent repository, tag `v1.0.2` (commit
`f718be28e078327d30153460bdda8457232daa05`), directory `proto/kagent/api/v1/`:

    https://github.com/kagent-dev/kagent/tree/v1.0.2/proto/kagent/api/v1

Licence: Apache-2.0, copyright the kagent authors. The licence text is in `../../LICENSE`
(`LICENSE` of the same tag). The files are not modified.

`../../buf.yaml` and `../../buf.lock` are ours (`buf.lock` keeps the protovalidate pin of the
upstream `proto/buf.lock`). The generated Go code is in `internal/kagent/gen`, checked in.

To regenerate, with `buf`, `protoc-gen-go` v1.36.11 and `protoc-gen-go-grpc` v1.6.2 on the PATH:

    buf generate
