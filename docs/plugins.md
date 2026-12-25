# Plugins

A plugin gives the agents on your Baton server more tools. It is a program somebody else wrote, in any language, that
speaks [MCP](https://modelcontextprotocol.io). Nearly every existing MCP server works without a change: you paste its
address or its package name. Plugins need the server role; on a Mac, your agents keep the MCP servers you gave them.

Today a plugin can bring tools. Triggers, channels, skills and engines are planned (see [ROADMAP.md](../ROADMAP.md)).

## Add one

Settings, Plugins. Everything that gives a plugin something asks for your passkey; taking it away never does.

1. **Add** it by its address, its npm or PyPI package with an exact version, or a git repository with a full commit id.
   Nothing starts.
2. **Paste its keys**, if it needs any. Baton stores them like its own and never shows them again.
3. **Start it once.** Baton lists the tools it offers.
4. **Tick the tools** agents may use, and approve. Nothing is ticked for you.
5. **Pick the projects** whose agents may use it.

## What it can and cannot do

- Agents reach a plugin only through Baton. They never see its address or its keys, and Baton removes the plugin's keys
  from its answers when they appear there unchanged.
- A package or repository runs in a slot of its own: a temporary user without a network, without your notes, repositories,
  Baton's data or other plugins. The one way out leads to the hosts you see on its card.
- npm packages are installed without their install scripts, Python packages only as ready-made wheels.
- When the plugin offers different tools, descriptions or inputs than you approved, Baton stops it, tells you, and marks
  what changed.
- An address must not hold a query, and a header that carries a key takes it as `${NAME}`, so no key is stored in the open.
- An answer is cut at 40,000 characters and marked for the agent as text from outside. A call may take a minute, a run
  may make 100 calls.
- Work projects, tasks tagged `#security` or `#prod` and report-only runs never get plugins. Stop all turns every plugin off.

**The risk that stays:** a plugin sees whatever an agent sends it, and that can include the project's code. A plugin can
also answer with text that tries to steer the agent. Allow a plugin only in projects where both are acceptable to you.

## Write one

Any MCP server that talks over stdin and stdout works. To let people install it from git, put `baton-plugin.toml` at the
top of the repository:

```toml
name = "weather"            # small letters, digits, single dashes
version = "1.0.0"
description = "Forecasts from example.com"
baton = ">=0.4"             # optional: the oldest Baton it works with

[[secret]]                  # optional: the plugin gets it as an environment variable
name = "WEATHER_TOKEN"
help = "Create it at example.com/tokens"

[network]
hosts = ["api.example.com"] # everything else is refused

[[mcp]]                     # exactly one
command = ["python3", "server.py"]
```

- Instead of `command` an `[[mcp]]` may have `url = "https://..."` and `headers = { Authorization = "Bearer ${WEATHER_TOKEN}" }`.
- The program starts in the repository's folder, which is restored to the approved commit at every start. `$HOME` is its
  own folder and outlives a restart.
- The network works only through `HTTPS_PROXY`, which is set. Python's `requests` and `httpx` and Node's `fetch` honour
  it by themselves; a program that opens its own connections has to use it.
- Dependencies have to be in the repository (at most 50 MB and 5,000 files), or publish the plugin on npm or PyPI instead.
- Python, Node and a shell are there. A program has 512 MB of memory.
- A manifest key Baton does not know is an error, so a typo never passes as a permission.
- Say honestly in a tool's annotations whether it only reads (`readOnlyHint`): Baton shows it to the owner.
