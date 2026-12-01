// Package runnerproto holds the Gitea Actions runner wire protocol
// (ping.v1 and runner.v1), vendored from gitea/actions-proto-def, and the Go
// code generated from it. See NOTICE.md for the pinned upstream commit.
//
// The generators are pinned as tool directives in tools/protogen/go.mod and
// run only through `go tool`; nothing is fetched at a version. Regenerate with
// `go generate ./runnerproto`; CI fails when that changes a committed file.
package runnerproto

//go:generate go tool -modfile=../tools/protogen/go.mod buf generate --template buf.gen.yaml proto
