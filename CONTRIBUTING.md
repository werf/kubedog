# Contributing to kubedog

## Before you start

For any significant change, open an issue first (or comment on an existing one) to agree with the maintainers on what to do and how. When the solution is agreed upon, proceed with the implementation and open a pull request.

For small changes, such as bugfixes of a few lines or documentation improvements, open a pull request directly.

Report security vulnerabilities privately as described in the [werf security policy](https://github.com/werf/werf/blob/main/SECURITY.md), not in public issues.

## Development

1. Fork and clone the repository.
1. Install Go: https://go.dev/doc/install
1. Install Task: https://taskfile.dev/docs/installation
1. Do `export TASK_X_REMOTE_TASKFILES=1`.
1. Make your changes.
1. Run `task format` and `task lint`.
1. Commit your changes. See [Commit/branch/PR naming](#commitbranchpr-naming) for the commit message format. The commit must be signed off (`--signoff`) as an acknowledgment of the [DCO](https://developercertificate.org/).
1. Push and open a pull request.

You can list all available tasks with `task -l`.

## Commit/branch/PR naming

The commit message format is `<commit-type>: <description>`.
The branch name format is `<commit-type>/<shortened-description>`.
The PR title format is `<commit-type>: <description>`.

The commit type is one of the following:
* feat: a new feature or an improvement (will bump the minor version)
* fix: a bug fix or a minor improvement (will bump the patch version)
* refactor: any other code change
* test: adding or changing tests
* chore: anything else

Examples of commit messages and PR titles:
* feat: track custom resources by readiness conditions
* fix: pods of an old ReplicaSet tracked as new

Examples of branch names:
* feat/track-custom-resources
* fix/old-replicaset-pods

## Code of conduct

This project follows the [Code of Conduct](CODE_OF_CONDUCT.md).
