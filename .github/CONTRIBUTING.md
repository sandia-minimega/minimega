Thank you for your interest in contributing to minimega! We welcome contributions from everyone and appreciate your efforts to improve our project. This guide will help you understand how to contribute effectively.

> Note: A failure to follow this guide may result in delay of PRs until there is compliance.

## Table of Contents

- [Getting Started](#getting-started)
  - [Development Container](#development-container)
- [How to Contribute](#how-to-contribute)
  - [Reporting Issues](#reporting-issues)
  - [Suggesting Enhancements](#suggesting-enhancements)
  - [Submitting Code](#submitting-code)
    - [EditorConfig](#editorconfig)
- [Code Quality](#code-quality)
- [Updating Actions](#updating-actions)
- [License](#license)

## Getting Started

1. **Fork the Repository**: Click the "Fork" button at the top right of the repository page to create your own copy of the project.

2. **Clone Your Fork**: Clone your forked repository to your local machine using:
   ```bash
   git clone https://github.com/<your-username>/minimega.git
   ```

3. **Set Upstream Remote**: Add the original repository as an upstream remote to keep your fork up to date:
    ```bash
    git remote add upstream https://github.com/sandia-minimega/minimega.git
    ```

4. **(Optional) Update Your Fork with Upstream**: To keep your fork up to date with the original repository, follow these steps:
    * Fetch the latest changes from the upstream repository
        ```bash
        git fetch upstream
        ```
    * Merge the changes from the upstream master branch into your local master branch
        ```bash
        git checkout master
        git merge upstream/master
        ```
    * Push the updated master branch to your forked repository
        ```bash
        git push origin master
        ```

### Development Container

On macOS or Windows, use the repository development container for Linux builds
and unit tests. Install Docker Desktop in Linux-container mode and the VS Code
[Dev Containers extension](https://marketplace.visualstudio.com/items?itemName=ms-vscode-remote.remote-containers),
open the repository, and run **Dev Containers: Reopen in Container**. See the
[development container guide](../.devcontainer/README.md) for checks, CLI usage,
worktree guidance, and runtime limitations.

## How to Contribute

> **For maintainers:** See the [Release Process](../doc/content/articles/developer/releases.md) documentation for information about creating and managing releases.

### Reporting Issues

If you encounter a bug or have a feature request, please open an issue in the [Issues](https://github.com/sandia-minimega/minimega/issues) section. Be sure to include:

- A clear description of the issue.
- Steps to reproduce the issue.
- Any relevant screenshots or logs.

### Suggesting Enhancements

We welcome suggestions for improvements! Please open an issue to discuss your ideas before implementing them.

### Submitting Code

1. **Create a Branch**: Create a new branch (on your fork of the repository) for your feature or bug fix using [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/) notation. The branch name should follow this format and must not contain `/`:
    ```bash
    type-short-description
    ```
    Where `type` can be one of the following:
    - `feat`: A new feature
    - `fix`: A bug fix
    - `perf`: A code change that improves performance
    - `docs`: Documentation only changes
    - `style`: Changes that do not affect the meaning of the code (white-space, formatting, etc.)
    - `refactor`: A code change that neither fixes a bug nor adds a feature
    - `test`: Adding missing tests or correcting existing tests
    - `build`: Changes to the build system or dependencies
    - `ci`: Changes to the CI workflows and their scripts
    - `chore`: Other changes that do not modify source or test files
    - `revert`: A revert of an earlier commit

    Example:
    ```bash
    git checkout -b feat-add-user-authentication
    ```

2. **Make Your Changes**: Implement your changes.

3. **Stage Your Changes**: Use the `git add` command to stage the changes you want to commit. You can stage specific files or all changes:
    To stage specific files:
    ```bash
    git add path/to/your/file1 path/to/your/file2
    ```

    To stage all changes:
    ```bash
    git add .
    ```

4. **Commit Your Changes**: Commit your changes using [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/) notation. Your commit message should follow this format:
    ```bash
    type(scope): subject
    ```
    * **Scope** is optional and can be used to indicate the area of the codebase affected by the change.
    * **Subject** should be a short description of the change.

    Example:
    ```bash
    git commit -m "feat(auth): add user authentication feature"
    ```
    If you need to write a longer commit message, you can do so by running `git commit`. This will open your default text editor where you can write a detailed commit message. The first line should be a brief summary conforming to the format above, followed by a blank line, and then a more detailed explanation.

    Example:
    ```bash
    feat(auth): add user authentication feature

    This commit introduces a new authentication system that allows users to log in using their email and password. It also includes validation for user input and error handling.
    ```

    If an AI agent contributed to the change, add a `Co-authored-by` trailer for it to the commit message.

5. **Run the Checks**: Run the Go checks and unit tests, then the repository-wide hooks (see [Code Quality](#code-quality)):
    ```bash
    ./scripts/check.bash
    ./scripts/test.bash
    make lint
    ```

6. **Keep One Commit on Top of `master`**: A pull request should have one commit, rebased onto the upstream `master` branch, unless separate commits are intentionally reviewable. To update a pull request, amend the commit and rebase:
    ```bash
    git fetch upstream
    git rebase upstream/master
    ```

7. **Push to Your Fork**: Push to your branch. CI runs on the pull request that you open in the next step. To run a workflow before that, use **Run workflow** in the **Actions** tab of your fork. After an amend or a rebase, push with `--force-with-lease`, not `--force`.

    Example:
    ```bash
    git push origin feat-add-user-authentication                     # the first push
    git push --force-with-lease origin feat-add-user-authentication  # after an amend or a rebase
    ```

8. **Open a Pull Request**: Go to the original repository and open a [pull request](https://github.com/sandia-minimega/minimega/pulls). Give it a Conventional Commits title, fill in the pull request template, and reference any related issues.

### Contributor names

If you are a new contributor, please ensure your first and last name is listed in [`CONTRIBUTORS`](../CONTRIBUTORS) without an email address.

### EditorConfig

Use EditorConfig support in your editor so basic formatting rules are applied automatically when `.editorconfig` files are present in the tree.

In Visual Studio Code ([VSCode](https://code.visualstudio.com/)):

1. Install the [EditorConfig for VS Code](https://marketplace.visualstudio.com/items?itemName=EditorConfig.EditorConfig) extension.
2. Open the `minimega` repository in VS Code.
3. Make sure the extension is enabled for your workspace.

Quick verification:

1. Open a file in a directory that has an `.editorconfig`.
2. Edit whitespace (for example indentation or trailing spaces) and save.
3. Confirm the file is formatted according to that directory's rules.

EditorConfig complements language-native formatters such as `gofmt`; continue to run language-specific formatters and tests before opening a pull request.

## Code Quality

This project uses [prek](https://prek.j178.dev/) (a Rust drop-in alternative to `pre-commit`) to enforce repository-wide checks such as `codespell`, `shellcheck`, `hadolint`, `yamllint`, `actionlint`, `zizmor`, `editorconfig-checker`, conventional commit validation, and general hygiene. The same checks run in CI via the [Lint workflow](workflows/lint.yml).

Install the dev tooling and register the git `pre-commit` and `commit-msg` hooks once:

```bash
make install-dev
```

Run every hook against every file manually:

```bash
make lint
# or, equivalently
prek run --all-files
```

To run only the hooks that fix files (for example trailing whitespace and line endings):

```bash
prek run --all-files --group fix
```

Go-specific formatting and vetting continue to be enforced by `scripts/check.bash` (invoked via `make check`) since the repo does not currently maintain a top-level `golangci-lint` configuration.

## Updating Actions

The GitHub Workflows refer to each action by a full version tag, such as `actions/checkout@v7.0.1`. The lockfile, [`.github/workflows/actions.lock`](workflows/actions.lock), records the commit of each action and of the actions that it uses. GitHub Actions runs only the recorded commits. See [Workflow dependency lockfiles](https://docs.github.com/en/actions/concepts/security/workflow-dependency-lockfiles) for more information.

The lockfile does not record container images. For example, `pypa/gh-action-pypi-publish` in [`python-publish.yml`](workflows/python-publish.yml) runs the container image that has the same tag as its `uses:` line.

Do not edit the lockfile by hand. The [`gh actions-lock`](https://github.com/github/gh-actions-lock) extension of the [GitHub CLI](https://cli.github.com/) writes it. To install the extension, run:

```bash
gh extension install github/gh-actions-lock
```

To update the version of an action, or after you add a workflow or change a `uses:` line:

1. Change the version tag in the `uses:` line, for example `@v7.0.0` to `@v7.0.1`.
2. Update the lockfile from the root of the repository:

    ```bash
    gh actions-lock
    ```

3. Review the changes, then commit the lockfile together with the workflow files.

To check the lockfile without changing any files, run:

```bash
gh actions-lock --verify
```

If a command reports an error, see the [troubleshooting guide](https://github.com/github/gh-actions-lock/blob/main/docs/troubleshooting.md) of the extension.

The `Actions lockfile` job of the [Lint workflow](workflows/lint.yml) runs the same check for every pull request.

## License
By contributing to this project, you agree that your contributions will be licensed under the [GNU General Public License v3.0](https://github.com/sandia-minimega/minimega/blob/master/LICENSE) License.
