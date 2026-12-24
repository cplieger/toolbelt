# Third-party notices

One file here includes third-party code: `aqua.go`, whose version constraint check is
ported from aqua. That project's license is reproduced below. Two more upstream projects
were followed closely enough to name their authors here, each beside the line of this code
that follows it, without any of their code being included.

## aquaproj/aqua

<https://github.com/aquaproj/aqua>, MIT.

`checkConstraint`, `satisfiesConstraint`, `constraintOps` and `commitHashRe` in `aqua.go`
are a port, modified by cplieger in 2026, of `compare`, `comparisons` and `commitHash` in
aqua's `pkg/expr/version_compare.go`.

```text
MIT License

Copyright (c) 2021 Shunsuke Suzuki

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

## houseabsolute/ubi

<https://github.com/houseabsolute/ubi>, MIT OR Apache-2.0.

`release.go` chooses one asset out of a forge release's file names in ubi's order:
installable extension first, then the single-candidate rule, then OS, then architecture.
The order is stated at `release.go:112-120` and runs at `release.go:131-165`. Ordering
architecture earlier lost 19 repositories on amd64 and 23 on arm64, and ubi's order
recovers them. The glibc-over-musl preference at `release.go:267-273` was settled by
checking what ubi does rather than by argument. ubi is Rust and this is Go, so no ubi
source was translated.

## aquaproj/aqua-registry

<https://github.com/aquaproj/aqua-registry>, MIT.

`aqua.go` implements the registry's package-definition schema, which is what lets the
catalog compiler unmarshal registry files directly. `AquaPackage` and its nested types
mirror the upstream field names (`aqua.go:24-95`; the schema is documented at
<https://aquaproj.github.io/docs/reference/registry-config>), `aquaTemplateFuncs` at
`aqua.go:140-152` provides the template helpers registry definitions reference, and the
extension-to-format table at `extract.go:40-42` follows the registry's documented rule
that an omitted format is inferred from the asset name's extension. Only the schema is
implemented; none of the registry's own definitions are in this repository.
