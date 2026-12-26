# Contributing

Thank you for your interest in contributing to the Cloudflare Tunnel Gateway Controller!

## Code of Conduct

Be respectful and constructive in all interactions. We welcome contributors of all experience levels.

## How to Contribute

### Reporting Issues

- Search existing issues before creating a new one
- Use the issue templates for bug reports and feature requests
- Provide as much detail as possible (versions, logs, reproduction steps)

### Submitting Pull Requests

1. Fork the repository
2. Create a feature branch from `master`
3. Make your changes
4. Ensure tests pass and linting is clean
5. Submit a pull request

Unless one of its labels exempts it, an issue or pull request with no activity for 60 days is labelled `lifecycle/stale` and closed 14 days later. Any comment or push resets the clock; a maintainer can label an item `lifecycle/frozen` to keep it open.

## Development Setup

See [Setup](setup.md) for detailed instructions.

Quick start:

```bash
git clone https://github.com/lexfrei/cloudflare-tunnel-gateway-controller.git
cd cloudflare-tunnel-gateway-controller
go mod download
go build ./...
make lint
```

## Local CI Checks

Before pushing, run the checks for the files you changed. CI runs these checks among others, including the envtest-tagged tests, which need `KUBEBUILDER_ASSETS`.

| Changed files | Required checks | Make target |
| --- | --- | --- |
| `*.go` | `go test -race ./...` and `make lint` | `make ci-go` |
| `api/v1alpha1/**` | `make generate`, committing the regenerated deepcopy code, chart CRDs and `docs/reference/api.md` | `make verify-generated` |
| `charts/**` | `helm unittest`, `helm lint`, `./hack/chart-reuse-values.sh`, `./hack/chart-examples.sh` and `make helm-docs`, which builds the helm-docs pinned in `hack/tools/go.mod`, committing the regenerated chart README | `make ci-helm` |
| `**/*.md` | `markdownlint-cli2 '**/*.md'` and `./hack/check-doc-links.sh` | `make lint-md` runs markdownlint only |
| `docs/**` | `mkdocs build --strict` | `make ci-docs` |

`--build-tags` makes the linter compile the e2e, conformance and envtest test files, which the linter otherwise skips. `mkdocs` needs `pip install --requirement requirements-docs.txt`.

## Commit Message Format

We use [Conventional Commits](https://www.conventionalcommits.org/):

```text
type(scope): brief description

Optional longer explanation.

Signed-off-by: Your Name <your@email.com>
```

Every commit needs a sign-off, and AI assistance is disclosed with one fixed trailer: the rules are in [Sign-off and AI Disclosure](https://github.com/lexfrei/cloudflare-tunnel-gateway-controller/blob/master/CONTRIBUTING.md#sign-off-and-ai-disclosure).

### Types

| Type | Description |
|------|-------------|
| `feat` | New feature |
| `fix` | Bug fix |
| `docs` | Documentation changes |
| `style` | Code style changes (formatting) |
| `refactor` | Code refactoring |
| `test` | Adding or updating tests |
| `chore` | Maintenance tasks |
| `ci` | CI/CD changes |
| `perf` | Performance improvements |
| `build` | Build system changes |

### Examples

```text
feat(controller): add support for GRPCRoute

fix(ingress): handle empty hostnames correctly

docs(readme): add installation instructions

chore(deps): update controller-runtime to v0.24.0
```

## Pull Request Process

1. **Title**: Use conventional commit format
2. **Description**: Fill out the PR template completely
3. **Tests**: Add tests for new functionality
4. **Linting**: Ensure `make lint` passes with no errors
5. **Documentation**: Update relevant docs
6. **Review**: Address reviewer feedback

### Testing PR Changes

Each PR automatically builds test artifacts. Links to test container images and Helm chart are posted as a comment on the PR, allowing you to test changes before merging.

### PR Checklist

- [ ] Code follows project style guidelines
- [ ] Tests added/updated for changes
- [ ] Documentation updated
- [ ] Commit messages follow conventional format
- [ ] All CI checks pass
- [ ] PR description is complete
- [ ] Proxy features touching request/response flow are validated against `fakeCloudflaredRespWriter` (`internal/proxy/handler_tunnelfake_test.go`), not just `httptest.NewServer` — see [Tunnel-mode response writer semantics](proxy-architecture.md#tunnel-mode-response-writer-semantics)

## Code Style

### Go Code

- Follow standard Go conventions
- Use `golangci-lint` for linting (config in `.golangci.yaml`)
- Maximum function length: 60 lines
- Maximum cyclomatic complexity: 15
- Add godoc comments to exported types and functions

### Linting

All linting errors must be fixed before merging:

```bash
# Run linter
make lint

# Auto-fix some issues
make lint-fix
```

The targets run `GOMEMLIMIT=8GiB golangci-lint run --timeout=15m --build-tags e2e,conformance,envtest`, the same limits as CI. A cold-cache run peaks near 17 GB unbounded and takes minutes, so a bare `golangci-lint run` has no memory bound and can be OOM-killed, and a `--timeout=5m` can expire; a timed-out run still prints `0 issues.` before the timeout error, so read the exit status, not that line.

### nolint Directives

If you must disable a linter, always provide an explanation:

```go
//nolint:funlen // controller setup requires multiple initialization steps
func Run(ctx context.Context, cfg *Config) error {
```

## Testing

### Running Tests

```bash
# All tests
go test -v ./...

# With race detector
go test -race ./...

# With coverage
go test -coverprofile=coverage.out ./...
```

### Helm Chart Tests

```bash
helm unittest charts/cloudflare-tunnel-gateway-controller
```

### Test Requirements

- Unit tests for new functionality
- Table-driven tests preferred
- Mock external dependencies
- Test error cases

## Documentation

### What to Document

- New features in README.md
- API changes in Gateway API docs
- Configuration options
- Breaking changes

### Documentation Style

- Use clear, concise language
- Include code examples
- Keep formatting consistent with existing docs

## Release Process

Releases are automated via GitHub Actions:

1. Version is determined by commit messages (semantic versioning)
2. Container images are built and pushed to GHCR
3. Helm chart is published to OCI registry
4. GitHub Release is created with changelog

## Getting Help

- Open an issue for questions
- Check existing documentation in `docs/`
- Review closed issues for similar problems

## License

By contributing, you agree that your contributions will be licensed under the BSD 3-Clause License.
