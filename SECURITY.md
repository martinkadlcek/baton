# Security policy

## Supported versions

Only the latest release receives security fixes. Upgrade before reporting, if you can.

## Reporting a vulnerability

Please do not open a public issue. Report privately through GitHub: on the repository's **Security** tab choose
**Report a vulnerability** (private vulnerability reporting / security advisories).

Include:

- the Baton version (`baton version`) and role (`local`, `server` or `satellite`);
- what an attacker needs (network position, a device token, a repository the agents work on, ...);
- steps to reproduce, or a proof of concept;
- the impact you see (secret disclosure, running work without the owner, writing outside a project, ...).

## What to expect

Baton has a single maintainer; responses are best effort. You should get an acknowledgement within about a week and
a fix or a plan once the report is confirmed. Credit is given in the advisory unless you ask otherwise.

## Scope

The security model is summarised in the [manual](docs/manual.md#safety). In scope are, among others: anything that lets a
device token, a repository's contents or an agent start work, read or change a stored secret, push somewhere other
than the configured Forgejo remote, bind a non-loopback address, or bypass the passkey session in the server role.
Vulnerabilities in the agent CLIs themselves (Claude Code, Codex, Gemini CLI, Antigravity, OpenCode) belong to their
vendors; report them there, and here only when Baton's isolation of them fails.
