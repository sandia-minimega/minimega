---
description: Install the minimega skill so that an AI coding agent can write command files, launch VMs, and debug experiments, and give the agent safe access.
status: new
---

# AI Agents

An AI coding agent, such as Claude Code, Codex, GitHub Copilot, Cursor, or
Gemini CLI, can write minimega command files, launch VMs, and find out why an
experiment failed. The minimega repository has an
[agent skill](https://agentskills.io) that teaches an agent how: a skill is a
folder of instructions that the agent reads when your request matches its
description.

The [`minimega` skill](https://github.com/sandia-minimega/minimega/tree/master/skills/minimega)
covers how to start and reach a daemon, the model of namespaces and VMs, the
mistakes that give no error, and a Docker or systemd deployment. For
everything else it sends the agent to `minimega -e help` and to these
articles.

## Install the skill

Use the method that fits your agent. The methods can install different
versions of the skill: see
[Match the skill version to your minimega version](#match-the-skill-version-to-your-minimega-version).

### GitHub CLI

The GitHub CLI (2.90 or later) installs the skill for any agent it knows.
`gh skill` is a preview feature. `--scope user` installs for all your
projects, and without it the skill goes into the current repository:

```bash
gh skill install sandia-minimega/minimega minimega --agent claude-code --scope user
```

`gh skill install --help` lists the agents. `gh skill update` updates the
skill later, unless you installed it at a version.

### Claude Code plugin

Claude Code (2.1.275 or later) installs the skill as a plugin:

```text
/plugin install minimega --marketplace sandia-minimega/minimega
```

### The `skills` CLI

The `skills` CLI (Node.js 22.20 or later) installs into the current
project, or for all your projects with `-g`. It sends anonymous usage data
unless you set `DISABLE_TELEMETRY=1`:

```bash
npx skills add sandia-minimega/minimega
```

### By hand

Copy `skills/minimega` from the repository into the skills directory of your
agent, such as `~/.claude/skills/` for Claude Code.

### Match the skill version to your minimega version

Each version of the skill describes the minimega version of the same commit.
A skill version that is newer than your minimega version can name a command
that your minimega version does not have. `minimega -version` prints the
release, such as `3.4.0`, then the commit and the date of the commit. The
release ends in `-dirty` if the build had uncommitted changes. Releases from
3.3.0 on have the skill. Give the GitHub CLI the release, without `-dirty`, or
the commit of your minimega version:

```bash
gh skill install sandia-minimega/minimega minimega@3.4.0 --agent claude-code --scope user
```

A skill that you install at a version stays at that version, so install it
again after you update minimega. Without a version, the GitHub CLI installs
the skill of the newest release. The other methods install the skill of the
`master` branch. When the skill and `minimega -e help` disagree, the help is
right.

## Give an agent safe access

!!! warning
    minimega has no users, roles, or tokens, and it normally runs as root. A
    program that can open the command socket (`minimega` in the base
    directory) can run every command. That includes `shell` and `background`
    on the host, and `mesh send` on the other nodes. So an agent that can open
    the socket of a root daemon has root on every node of the mesh.

    The [mesh](cluster.md) has no authentication either: a host that can reach
    the mesh port (`-port`, 9000 by default) can send commands. Run minimega
    only on a network that you trust.

Keep the base directory closed to other users, and do not
share it with a container that an agent runs in.
[Security considerations](security.md) describes each interface of minimega
and what protects it.

Watch the agent, or approve each command that changes something. Also:

* **Use a host that you can lose**, such as a test host or a VM. The
  [Docker container](docker.md#starting-the-container) does not protect its
  host: it runs privileged, with the `/dev` of the host.
* **Give the agent a namespace**, such as `minimega -e namespace agent vm info`.
  This only prevents accidents: any command can name another namespace.
* **Name the commands to ask about first.** Some reach past the namespace:
  `quit`, `nuke`, `clear all`, `clear vlans all`, and `clear namespace`. Others
  run a program on a host: `shell`, `background`, and `mesh send`.
* **Ask for output that is safe to parse**, such as `.json true vm info`.
* **Protect [miniweb](miniweb.md).** Set `-namespace`, `-cert`, `-key`, and
  `-passwords`, with a password entry for `/`. Leave out `-console`. A password
  entry protects a URL path, not a namespace. The `/files/` pages show the
  shared files of every namespace.
* **Use phēnix roles.** If [phēnix](https://phenix.sceptre.dev/) manages
  minimega, a token can allow only some experiments: see
  [user administration](https://phenix.sceptre.dev/latest/user-administration/).

## This documentation for agents

This site follows the [llms.txt](https://llmstxt.org) convention:

* <https://sandia-minimega.github.io/minimega/llms.txt> is an index of the
  pages.
* Each page is also there as Markdown: add `index.md` to its address, such
  as <https://sandia-minimega.github.io/minimega/articles/networking/index.md>.
* <https://sandia-minimega.github.io/minimega/llms-full.txt> is every page in
  one file. It is large.
