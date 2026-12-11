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

Use the way that fits your agent. Each one gives the agent the same skill.

**GitHub CLI** (2.90 or later; `gh skill` is a preview) installs the skill
for any agent it knows. `--scope user` installs for all your projects, and
without it the skill goes into the current repository:

```bash
gh skill install sandia-minimega/minimega minimega --agent claude-code --scope user
```

`gh skill install --help` lists the agents. `gh skill update` updates the
skill later, unless you installed it at a version.

**Claude Code** (2.1.275 or later) installs the skill as a plugin:

```text
/plugin install minimega --marketplace sandia-minimega/minimega
```

**The `skills` CLI** (Node.js 22.20 or later) installs into the current
project, or for all your projects with `-g`. It sends anonymous usage data
unless you set `DISABLE_TELEMETRY=1`:

```bash
npx skills add sandia-minimega/minimega
```

**By hand**, copy `skills/minimega` from the repository into the skills
directory of your agent, such as `~/.claude/skills/` for Claude Code.

### Match the skill to your minimega

A skill describes the minimega of the commit it comes from, so a skill that
is newer than your minimega can name a command that you don't have.
`minimega -version` prints your release, such as `3.4.0`, then the commit
and the build date. Releases from 3.3.0 on have the skill. Give the release
or the commit to the GitHub CLI:

```bash
gh skill install sandia-minimega/minimega minimega@3.4.0 --agent claude-code --scope user
```

A skill that you install at a version stays at that version, so install it
again after you update minimega. Without a version, the GitHub CLI installs
the skill of the newest release. The other ways install the skill of the
`master` branch. When the skill and `minimega -e help` disagree, the help is
right.

## Give an agent safe access

!!! warning
    minimega has no users, roles, or tokens, and it normally runs as root.
    The file permissions of the base directory, and of the command socket
    `minimega` in it, are the only access control: a program that can open
    the socket can run every command. That includes `shell` and `background`,
    which run a program on the host as the user of the daemon, and
    `mesh send`, which runs a command on the other nodes. So an agent that
    can run `minimega -e` on a daemon that runs as root has root on that host
    and on every other node of the mesh.

The mesh has no authentication either. A host that can reach the mesh port
of a daemon (`-port`, 9000 by default) can connect to it and send it
commands, so run minimega only on a network that you trust. Keep the base
directory closed to other users, and do not share it with a container that
an agent runs in.

Because of that, watch an agent that works with minimega, or approve each
command that changes something. These habits make an agent safer and more
accurate. The skill teaches some of them, and you can ask for all of them:

* **A host that you can lose.** Let the agent learn and experiment on a test
  host, a VM, or the [Docker container](installing.md#docker-container), not
  on a cluster that runs the work of other people.
* **A namespace of its own.** `minimega -e namespace agent vm info` runs one
  command in the namespace `agent`, and `clear namespace agent` destroys that
  namespace and kills only its VMs. A namespace prevents accidents. It does
  not stop a command: any command can name another namespace.
* **Commands to ask about first.** Tell the agent to ask before a command
  that reaches past its namespace (`quit`, `nuke`, `clear all`,
  `clear vlans all`, and `clear namespace` with another name or `all`), and
  before one that runs a program on a host (`shell`, `background`, and
  `mesh send`). minimega has no dry run: `read <file> check` checks only the
  syntax of a command file.
* **Output to read.** A modifier before a command gives stable output, such
  as `.json true vm info` or `.columns name,state vm info`. An agent that
  reads the default table by position makes mistakes.
* **miniweb, with a password file.** [miniweb](miniweb.md) is the web
  interface of minimega. Each `-passwords` entry protects the URL paths that
  start with its path. No entry limits a user to one namespace: a user with a
  `/vm/node1` entry can also send `POST /vm/node1/stop?namespace=other`. Only
  `-namespace` limits miniweb to one namespace. A path that no entry matches
  needs no password, so the file needs an entry for `/`, as `-bootstrap`
  writes. Without a password file, anyone who can reach its port gets all
  that it serves. Leave out `-console`, which lets a user run any command.
* **phēnix, when it manages minimega.** [phēnix](https://phenix.sceptre.dev/)
  has users and roles for its REST API, so an agent can get a token that
  allows only some experiments. See
  [its user administration page](https://phenix.sceptre.dev/latest/user-administration/).

## This documentation for agents

This site follows the [llms.txt](https://llmstxt.org) convention:

* <https://sandia-minimega.github.io/minimega/llms.txt> is an index of the
  pages.
* Each page is also there as Markdown: add `index.md` to its address, such
  as <https://sandia-minimega.github.io/minimega/articles/vlans/index.md>.
* <https://sandia-minimega.github.io/minimega/llms-full.txt> is every page in
  one file. It is large.
