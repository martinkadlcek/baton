# Plugins

A plugin is something somebody else wrote, in any language. It can hold one or more of these:

- **Tools** for the agents on your Baton server, over [MCP](https://modelcontextprotocol.io). Nearly every existing MCP
  server works without a change: you paste its address or its package name.
- **A trigger**: it looks at something on a schedule and proposes tasks, such as one for every new GitHub issue.
- **A channel**: it carries Baton's notifications somewhere Baton does not know, such as Pushover.
- **Skills**: guides your agents read when a task fits, in the common `SKILL.md` format. A repository that holds only a
  `SKILL.md` works as it is.
- **Routine templates**: they fill the form of a new routine; you pick the project and save.

Plugins need the server role; on a Mac, your agents keep the MCP servers you gave them. Engines are planned
(see [ROADMAP.md](../ROADMAP.md)). Plugins to try and to copy are in [examples/plugins](../examples/plugins).

## Add one

Settings, Plugins. Everything that gives a plugin something asks for your passkey; taking it away never does.

1. **Add** it from the public list on that page, or by its address, its npm or PyPI package with an exact version, or a git repository with a full commit id
   and, if the plugin is not at its top, its folder. Everything but tools comes only from git. Nothing starts.
2. **Paste its keys** and fill in its settings, if it has any. Baton stores keys like its own and never shows them again.
3. **Start it once**, if it has tools. Baton lists them.
4. **Tick what it may do**, and approve: each tool, each guide, its trigger, its channel. Nothing is ticked for you, and
   you can read a guide in full first.
5. **Pick the projects** whose agents may use it, or where it may propose tasks. A trigger may ask for a setting for each
   project, such as the repository to watch.
6. **Try it.** "Show what it would file" runs a trigger and files nothing; "Send a test" sends a message through a channel.

## What it can and cannot do

- Agents reach a plugin only through Baton. They never see its address or its keys, and Baton removes the plugin's keys
  from its answers when they appear there unchanged.
- A package or repository runs in a slot of its own: a temporary user without a network, without your notes, repositories,
  Baton's data or other plugins. The one way out leads to the hosts you see on its card.
- npm packages are installed without their install scripts, Python packages only as ready-made wheels.
- When the plugin offers different tools, descriptions or inputs than you approved, Baton stops it, tells you, and marks
  what changed.
- An address must not hold a query, and a header that carries a key takes it as `${NAME}`, so no key is stored in the open.
- Removing keys from what a plugin says guards against accidents. A hostile plugin can always disguise its own key.
- An answer is cut at 40,000 characters and marked for the agent as text from outside. A call may take a minute, a run
  may make 100 calls.
- Work projects, tasks tagged `#security` or `#prod` and report-only runs never get plugins. Stop all turns every plugin off.

- A trigger's task is held and tagged `#from-plugin`, its text quoted; nothing starts it but you. Baton files the same
  thing once per project, and at most 10 tasks a day for each plugin; what is over waits for the next day.
- A channel gets the text the other channels get. A message about a work project says only "Open Baton". Only the running
  server sends through it, not commands such as a backup that alert on their own.
- A plugin runs one program at a time: a trigger or a message waits for an agent's call to end, and an agent's
  call for them. A trigger gets 30 seconds, a message 12; a message that did not get through is tried again later.

- A skill is text: Baton runs nothing of it and puts nothing into your repository. An agent of an allowed project sees its
  description and can read it. It is told that the task and your project's rules come first. Files that are not plain text,
  or hold invisible characters, are left out, and the page names them.
- A routine template does nothing until you save the form, with your passkey as for any routine. It cannot choose the
  project, the model or a cost cap, nor let tasks start on their own.

**The risk that stays:** a plugin sees whatever an agent sends it, and that can include the project's code. A plugin can
also answer with text that tries to steer the agent. Allow a plugin only in projects where both are acceptable to you.
A trigger brings in what strangers wrote: read a task before you release it. A channel reads every notification you get.
A guide steers your agents on purpose: read it before you tick it.

## Write one

```sh
baton plugin new weather --kind tools   # or trigger, channel, skill, routine
baton plugin check weather --run
```

`new` writes a small example that works. `check` reads a folder with the rules of an install and lists what the owner will
see. With `--run` it also starts the programs once: the tools are listed, a trigger's tasks shown, a test message sent. Keys
and settings come from environment variables of the same name. An install takes a commit, while `check` reads the folder as it
is now, without the files a `.gitignore` names (even if they are committed): commit everything before you publish. **It runs on your machine without the sandbox**, so use
it only on code you know; its network rules do apply to programs that honour the proxy. A process your program detaches from itself may stay behind.

Any MCP server that talks over stdin and stdout works. To let people install it from git, put `baton-plugin.toml` at the
top of the repository or in a folder of it:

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

[[setting]]                 # optional: a value that is not a key, an environment variable too
name = "UNITS"
help = "metric or imperial"

[[mcp]]                     # at least one part; at most one [[mcp]], [[trigger]] and [[channel]]
command = ["python3", "server.py"]

[[trigger]]
command = ["python3", "warnings.py"]
every = "1h"                # 5m to 24h

[[channel]]
command = ["python3", "send.py"]

[[skill]]                   # up to 20
path = "skills/reading-forecasts"

[[routine]]                 # up to 10
name = "Forecast accuracy"
kind = "report"             # or "plan", with ready_target (1-10) and max_new (1-5)
repeat = "weekly"           # or "daily"
weekday = 1                 # 0 is Sunday
time = "07:00"
size = "s"
instructions = "Compare last week's forecasts with what happened."
```

- Instead of `command` an `[[mcp]]` may have `url = "https://..."` and `headers = { Authorization = "Bearer ${WEATHER_TOKEN}" }`.
- **A trigger** runs once for every allowed project and prints one JSON object a line:
  `{"key": "...", "title": "...", "text": "..."}`. The key names the thing itself, such as its address; Baton files a key
  once, so the program need not remember what it printed. Any other output, or an exit code other than 0, fails the run,
  and nothing of it is filed. In a plugin that is only a trigger, a setting with `per_project = true` has its own value in
  every project.
- **A channel** gets one JSON object on stdin, `{"id": "...", "text": "..."}`. Exit code 0 means sent; anything else means
  not sent, and Baton may try again. A repeat of the same delivery has the same id.
- **A skill** is a folder with a `SKILL.md` that starts with `name` and `description` between two `---` lines. Write in the
  description when to use it: that is all an agent sees before it opens the guide. Other text files of the folder can be
  read one by one, so name them in the guide. Scripts are only text to an agent and are not in its folder.
- A plugin of only skills and routines runs nothing, so it may not ask for a key, a setting or a host.
- Whatever a trigger or a channel writes to stderr is shown on the plugin's card when it fails.
- The program starts in the plugin's folder, which is restored to the approved commit at every start. `$HOME` is its
  own folder and outlives a restart.
- The network works only through `HTTPS_PROXY`, which is set. Python's `requests` and `httpx` and Node's `fetch` honour
  it by themselves; a program that opens its own connections has to use it.
- Dependencies have to be in the repository (at most 50 MB and 5,000 files), or publish the plugin on npm or PyPI instead.
- Python, Node and a shell are there. A program has 512 MB of memory.
- A manifest key Baton does not know is an error, so a typo never passes as a permission.
- Say honestly in a tool's annotations whether it only reads (`readOnlyHint`): Baton shows it to the owner.

## Publish it

Anyone can add a plugin by its address, so publishing needs nobody's permission. To be found, add an entry to
[plugins/index.toml](../plugins/index.toml) with a pull request:

```toml
[[plugin]]
name = "weather"                 # as in its manifest; the list is sorted by it
description = "Forecasts from example.com"
offers = ["tools"]               # tools, tasks, notifications, skills, routines
kind = "git"                     # or npm, pypi, url
ref = "https://github.com/you/weather.git"
version = "<the full 40-character commit id>"
path = "plugin"                  # optional: its folder
```

`go test ./internal/plugins` checks the format. The list is part of each Baton release and is never fetched. Being listed
means only that the format is right: nobody has reviewed the code, and the page says so.
