# Vendored protocol definitions

`proto/ping/v1/*.proto` and `proto/runner/v1/*.proto` are copied unchanged from
the Gitea Actions protocol definitions:

- Upstream: <https://gitea.com/gitea/actions-proto-def>
- Commit: `76f60819a39884935960261fed8482056ecff08a` (`v0.4.0-7-g76f6081`,
  "build: generate the connect code with connect-go v2 (#20)")
- Licence: MIT, Copyright (c) 2022 The Gitea Authors. The upstream licence text
  is `proto/LICENSE.gitea-actions-proto-def`.

`gen/` is generated from them (see `generate.go`) and carries no hand edits.
Upstream's own generated Go module, `gitea.dev/actionslib`, is not imported:
the schema is vendored here, so the dependency surface stays at
`connectrpc.com/connect/v2` and `google.golang.org/protobuf`.

The connect code targets `connectrpc.com/connect/v2`, the same major version
gitea-runner v6.0.1 uses (its `internal/pkg/client/http.go`). The wire protocol
is identical to connect v1's.

## Regenerating

    go generate ./runnerproto

The generators (`buf`, `protoc-gen-go`, `protoc-gen-connect-go`) are `tool`
directives of the side module `tools/protogen`, whose `go.sum` pins them; they
run only through `go tool`. CI regenerates and fails on any diff.

To update the vendored files, copy them from a new upstream commit, edit the
commit above, and regenerate.
