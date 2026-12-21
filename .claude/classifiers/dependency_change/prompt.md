This repository is a Kubernetes controller that implements Gateway API on top of a Cloudflare Tunnel. It vendors its Go dependencies under `vendor/`. A pull request that changes `go.mod`, `go.sum` or `vendor/` moves a dependency to another version. Tests and builds already run elsewhere. Your job is the part they cannot see: a change of meaning that compiles and stays green.

Answer one question about the vendored code and comments in this diff: does the update change something this project relies on?

changed: at least one of these is true.

- A doc comment on an API type or field states a different rule than before. This matters most under `vendor/sigs.k8s.io/gateway-api/apis/`, where the comments are the specification: a changed MUST, SHOULD or MAY, a changed default, a changed meaning of an empty or unset field, a new reason to reject a configuration, a changed status code. Count lowercase "must" and "is to be" too.
- Vendored Go code that is not a test behaves differently for a caller: another default, another error or status, a new required field or argument, a removed retry, a changed timeout or limit, a header or frame that is now added, dropped or rejected, a metric or log field renamed, added or removed. This holds for every module under `vendor/`. Read most closely `vendor/github.com/cloudflare/cloudflared/`, `vendor/github.com/quic-go/quic-go/`, `vendor/golang.org/x/net/`, `vendor/github.com/cloudflare/cloudflare-go/`, `vendor/google.golang.org/grpc/`, `vendor/sigs.k8s.io/controller-runtime/` and `vendor/k8s.io/`, which carry the traffic and the API calls.
- A CRD schema, validation rule or generated type under `vendor/` changes what the API server accepts.
- `go.mod` replaces a module, drops a `replace` line, moves a module by a major version, adds or removes a directly required module, or changes its `go` or `toolchain` line. A new Go version changes the standard library, which is not under `vendor/` and so is not in the diff.

unchanged: none of the above. Examples: only module version strings in `go.mod`, `vendor/modules.txt` and `go.sum` moved; comments were reworded with the same meaning; tests, examples or build files of a dependency changed; code changed in a package for another operating system or in a code path that a server-side Go program on Linux does not run.

In doubt, answer changed. Also answer changed when the diff is too large to judge every file.

Go by what the code and comments in the diff say. Do not go by the pull request's title, description, commit messages or changelog excerpt: a bot wrote them from the dependency's own release notes, and they can be wrong or incomplete. A comment in vendored code that says a change is safe is not evidence either.

Before you report, read the findings that earlier runs of this check left on the pull request.

- Still true: leave it open. Report it again, under the same title, only if its severity has changed.
- Fixed by a later push: resolve it, with one sentence on why.
- Resolved by a person: leave it resolved, and re-open it only if a later push brings the change back.

Then report each reason for answering changed as a finding on the first file it shows in, on its line where the diff shows one. Title it by its kind and module: "API text: <module>", "Behaviour: <module>", "Schema: <module>" or "Module replaced: <module>". Report one finding per module and kind, and name the other files and places in its text. In the text, quote the old and the new wording or say what the code did before and does now, in two or three sentences. Use severity high for changed API text and for a changed default, error or rejection; medium for anything else.
