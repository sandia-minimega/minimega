minimega
========

minimega is a tool for launching and managing virtual machines. It can run on
your laptop or distributed across a cluster. minimega is fast, easy to deploy,
and can scale to run on massive clusters with virtually no setup.

See the [minimega documentation](https://sandia-minimega.github.io/minimega/)
for installation, usage, API, and training guides.

## AI agents

The [`skills/`](skills/) directory has an [agent skill](https://agentskills.io),
`minimega`, that teaches an AI coding agent to use minimega. Install it with
the GitHub CLI (2.90 or later), for Claude Code or another agent:

```bash
gh skill install sandia-minimega/minimega minimega --agent claude-code --scope user
```

Or install it as a Claude Code plugin:

```text
/plugin install minimega --marketplace sandia-minimega/minimega
```

[AI Agents](https://sandia-minimega.github.io/minimega/articles/ai-agents/) in
the documentation has the other ways to install, how to match the skill to
your minimega version, and how to give an agent safe access.

## Contributing

This repository uses [prek](https://prek.j178.dev/) (a Rust drop-in alternative
to `pre-commit`) to enforce repository-wide checks (shell linting, YAML
linting, Dockerfile linting, GitHub Actions workflow linting, EditorConfig
rules, spell-checking, conventional commit messages, and general hygiene). The same checks run in CI via the
[Lint workflow](.github/workflows/lint.yml).

Install the dev tooling and register the git `pre-commit` and `commit-msg` hooks
once:

```bash
make install-dev
```

Run all hooks against every file manually:

```bash
make lint
# or, equivalently
prek run --all-files
```

See [CONTRIBUTING.md](.github/CONTRIBUTING.md) for additional contribution
guidelines, including conventional commit conventions and EditorConfig setup.
