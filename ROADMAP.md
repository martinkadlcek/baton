# Roadmap

What we intend to work on, without dates. Nothing here exists yet; what does is in [README.md](README.md) and
[CHANGELOG.md](CHANGELOG.md). Open an issue to argue for an order or to take one.

## Next

- Plugins: separate programs in any language that anyone can publish and you install without changing Baton. Each one
  runs in its own sandbox and gets only what you allow, per project. Tools for agents (any MCP server) come first and are
  in `main`, and so are triggers that propose tasks ("a new GitHub issue") and channels; next are skills, routine
  templates and a public list, then engines.
- Two-way chat outside Telegram, starting with Matrix. Today the other channels only send.
- Email as a notification channel.

## Later

- GitHub as the server's remote, beside Forgejo.
- Preview deployments of an agent's branch.
- A weekly restore test of the encrypted backups.

## Out of scope

- A general personal assistant. Baton does coding work in your repositories.
- Agents that answer decisions, raise their own budget or merge past the checks.
- A hosted service, or running agents for several people on one server.
