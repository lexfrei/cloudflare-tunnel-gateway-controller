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

See [docs/development/setup.md](docs/development/setup.md) for detailed setup instructions.

Quick start:

```bash
git clone https://github.com/lexfrei/cloudflare-tunnel-gateway-controller.git
cd cloudflare-tunnel-gateway-controller
make check-deps  # verify required tools are installed
make build       # build the controller binary
make test        # run tests
make lint        # run linter
```

Run `make help` to see all available targets.

## Local CI Checks

Before pushing, run the checks for the files you changed. CI runs these checks among others, including the envtest-tagged tests, which need `KUBEBUILDER_ASSETS`.

| Changed files | Required checks | Make target |
| --- | --- | --- |
| `*.go` | `go test -race ./...` and `make lint` | `make ci-go` |
| `charts/**` | `helm unittest`, `helm lint` and `make helm-docs`, which builds the helm-docs pinned in `hack/tools/go.mod`, committing the regenerated chart README | `make ci-helm` |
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

### Sign-off and AI Disclosure

- **Sign off every commit** with `git commit --signoff`, which adds the `Signed-off-by` line. A DCO check runs on every pull request, and maintainers do not merge a pull request until it passes. The sign-off certifies the [Developer Certificate of Origin](https://developercertificate.org/): you have the right to submit the change under the project license.
- **Disclose AI assistance** with exactly one trailer line, `Assisted-by: LLM`, in the commit message. Do not name a model or vendor in any trailer or byline: no `Co-Authored-By: <model> <noreply@...>`, no `Generated-by`, no "Generated with <tool>" line in commit messages or PR bodies, and no links to assistant sessions or transcripts. Reviewers learn that AI was involved, and the permanent history does not advertise a vendor.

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

chore(deps): update controller-runtime to v0.22.4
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

# Lint markdown files
make lint-md
```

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
make test

# With race detector
make test-race

# With coverage report (coverage.out)
make test-coverage
```

### Helm Chart Tests

```bash
make helm-test
```

### Test Requirements

- Unit tests for new functionality
- Table-driven tests preferred
- Mock external dependencies
- Test error cases

## Documentation

### What to Document

- New features in README.md
- API changes in [docs/gateway-api/index.md](docs/gateway-api/index.md)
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
