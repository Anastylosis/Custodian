# custodian for LLM agents

This directory lets an AI assistant run custodian for you: find duplicates, explain
them, and do the cleanup you agreed to.

It holds one skill, [`skills/custodian/`](skills/custodian/SKILL.md), in the
[Agent Skills](https://agentskills.io) format: a `SKILL.md` file with a short header,
which Claude, OpenAI Codex, Grok Build and most open-source coding agents read.

The assistant needs a shell on a machine where `custodian` is
[installed](../README.md#install) and configured. The skill makes it show you the dry
run first, and ask before anything that changes your library: every `--commit` (`apply`, `prune`,
`undo`, `file`, `captions apply`, `identify`, `doctor --generate-phashes`), the
`groups` rulings and `sync --rebind-server`.

Apps that support local MCP servers can use `custodian mcp`, with or without the
skill. It reads and previews, and changes only what the config allows. See [the manual](../MANUAL.md#custodian-mcp).

## Installing the skill

Run these in a copy of this repository, and start a new session afterwards.

| Assistant | Command |
|---|---|
| Claude Code | `mkdir -p ~/.claude/skills && cp -r llm/skills/custodian ~/.claude/skills/` |
| OpenAI Codex | `mkdir -p ~/.agents/skills && cp -r llm/skills/custodian ~/.agents/skills/` |
| Grok Build | `mkdir -p ~/.grok/skills && cp -r llm/skills/custodian ~/.grok/skills/` |
| OpenCode | nothing more if it is installed for Claude Code or Codex, since it reads both folders; else `mkdir -p ~/.config/opencode/skills && cp -r llm/skills/custodian ~/.config/opencode/skills/` |

Other agents that read `SKILL.md` folders take the same folder in their own place. For
one project only, use `.claude/skills` or `.agents/skills` inside it. The assistant
picks the skill up when you ask about its subject. To call it by name, type
`/custodian` in Claude Code and Grok Build, or `$custodian` in Codex.

**Claude desktop and claude.ai.** Zip the folder
(`cd llm/skills && zip -r custodian.zip custodian`) and upload it under Customize → Skills.
There it cannot run a program on your computer; it can only explain output that you
paste. In Claude desktop, the MCP server above does work.

## Local models

A model without an agent around it (Ollama, llama.cpp, vLLM, LM Studio) needs two things
from you:

1. A system prompt: the body of [`SKILL.md`](skills/custodian/SKILL.md), everything
   below the second `---`.
2. A tool to call: [`tools.json`](tools.json) defines one function, `run_custodian`, in
   OpenAI's function-calling format. Your program runs `custodian` with the arguments
   the model asks for, as a list and never through a shell, and sends back stdout,
   stderr and the exit code.

Before running a call, check the arguments yourself: refuse `--commit`, `--yes`,
`--rebind-server` and `groups` with `confirm`, `dismiss`, `restore` or `complete`
unless you have confirmed them with the person. Small models follow the skill's "ask
first" rules less reliably than large ones. Use a model trained for tool calling.

A test (`TestLLMDocs`) fails when something named in this directory stops existing.
