# tools/protogen

Pinned generators for `runnerproto` (`go generate ./runnerproto`), run only
through `go tool -modfile=tools/protogen/go.mod`.

`google.golang.org/protobuf` is pinned to the TAGGED release v1.36.12, the
newest non-prerelease tag (v1.36.13 is not tagged). buf v1.75.0 required an
untagged pseudo-version of it, so buf is held at v1.74.0, which builds with the
tag. Do not raise buf until it builds against a tagged protobuf, or say here
why a pseudo-version is unavoidable. The generated files carry
`protoc-gen-go v1.36.12`.
