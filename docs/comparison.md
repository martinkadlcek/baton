# Baton, OpenClaw and Hermes Agent

Checked on 2026-12-22 against the projects' own documentation (OpenClaw 2026.12.17, Hermes Agent 1.0.8). Both move
fast: if something here is out of date or unfair, please open an issue. "Not documented" means we did not find it in the
pages listed below, not that it cannot be done.

## The short version

**OpenClaw and Hermes Agent are personal assistants that can also write code. Baton only does the coding part: it takes
work from your backlog, lets the coding agent you already use do it, checks the result itself and stops at the limits you
set.** Many people will want one of them *and* Baton.

Pick **OpenClaw** or **Hermes Agent** if you want an assistant in your chat apps: mail, calendar, voice, a large
catalogue of skills, 20 or more messaging channels. Baton has none of that and does not plan to.

Pick **Baton** if you have several repositories and want coding agents to work through a backlog while you are away,
without having to trust what an agent says about its own work.

## What Baton does differently

1. **The agent does not grade itself.** After a run Baton runs the secret scan, the TLS check, linters and tests on the
   commits the agent made. What the agent claims is not evidence.
2. **What was checked is what gets merged.** A merge takes exactly the commit the checks saw, or it is refused.
3. **Spending limits that stop work.** Caps per run, per project and day, per day and per month. If Baton cannot read
   what was spent, it starts nothing.
4. **You decide, in writing.** Work and open questions live in a `BACKLOG.md` in each repository. Agents may propose
   decisions; only you answer them. Automatic merging is off until you allow it for a project, and changes to CI,
   dependencies, migrations or agent rules never merge on their own.
5. **Closed by default on a server.** Agents run as a separate user and reach only an allowlist of hosts. They
   hand back a verified git bundle and never hold the key that pushes to your repositories.
6. **Your agents, your subscription.** Baton starts the real Claude Code, Codex, Gemini CLI, Antigravity CLI or OpenCode
   and routes tasks by size, with fallbacks.

## Side by side

| | Baton | OpenClaw | Hermes Agent |
| --- | --- | --- | --- |
| Made for | Coding agents over many repositories | A personal assistant in your channels [1] | A self-improving general agent [6] |
| Task board | `BACKLOG.md` per repository, plus a web board | Yes, the Workboard plugin [2] | Yes, Kanban [7] |
| A separate worktree per coding task | Yes | Yes, managed worktrees [3] | Yes [7] |
| Who does the coding | Claude Code, Codex, Gemini CLI, Antigravity (experimental), OpenCode | Its own agent, or Claude Code, Codex and Copilot through plugins [4] | Its own agent, optionally with Codex's runtime; can drive other CLIs in a terminal [7][8] |
| Checks before a task counts as done | Run by Baton, on the agent's commits | "`passed` is what the worker reported, not an independent check" [2] | Required GitHub checks can block a card; no local gate documented [7] |
| Spending cap that stops work | Per run, project, day and month | Shows the providers' own figures; no cap of its own documented [5] | Iteration limits; no daily or per-task money cap documented [7][9] |
| Isolation by default | Server: separate user and a host allowlist. **On your own computer: none** | Off by default; when on, containers without network [10] | Local commands by default; container backends available [8] |
| Messaging channels | Telegram both ways; Discord, Slack, Mattermost, ntfy, Gotify, Matrix and webhooks to send only | 20+ [1] | 20+ [6] |
| Voice | No | Yes [1] | Yes [6] |
| Skills and plugins | A small set of rules and skills | ClawHub, a public registry [11] | Skills it writes and improves itself [6] |
| Learns by itself | Weekly proposals you approve | - | Yes, its main idea [6] |
| Maturity | 0.1, small, one main author | Large community, frequent releases | Large community, frequent releases |
| License | Apache-2.0 | MIT | MIT |

## What to know before you choose Baton

- It is a first release for **one owner**; there are no teams or roles.
- On your own computer agents run as you, as they do when you start them yourself. The isolation above needs the Linux
  server setup, which takes more work and uses a Forgejo server for the repositories.
- Costs are API-equivalent estimates from usage logs. On a subscription they are not what you pay.
- Checks catch mistakes, not every bad idea. Read what you merge.

## Sources

1. <https://github.com/openclaw/openclaw>
2. <https://docs.openclaw.ai/cli/workboard>
3. <https://docs.openclaw.ai/concepts/managed-worktrees>
4. <https://docs.openclaw.ai/start/why-openclaw>
5. <https://docs.openclaw.ai/concepts/usage-tracking>
6. <https://github.com/NousResearch/hermes-agent> and <https://hermesagent.com/docs/>
7. <https://hermesagent.com/docs/user-guide/features/kanban>
8. <https://hermesagent.com/docs/user-guide/features/tools> and
   <https://hermesagent.com/docs/user-guide/features/codex-app-server-runtime>
9. <https://hermesagent.com/docs/user-guide/features/delegation>
10. <https://docs.openclaw.ai/gateway/sandboxing/images-and-setup> and
    <https://docs.openclaw.ai/gateway/sandboxing/modes-scope-and-backend>
11. <https://docs.openclaw.ai/tools/skills>

OpenClaw and Hermes Agent are the work and names of their owners; Baton is not affiliated with either.
