import { useState, type FormEvent } from "react";
import { api, type PluginInstall, type PluginKind, type PluginListed, type PluginState, type PluginView, type PluginsView } from "../api";
import { ConfirmButton } from "../components/ConfirmButton";
import { timeAgo, useQuery } from "../lib";
import { withStepUp } from "../stepup";
import "./autopilot.css";
import "./plugins.css";

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));
type Ask = <T>(fn: () => Promise<T>) => Promise<T>;
type Act = (fn: () => Promise<PluginsView>) => Promise<void>;

const STATE: Record<PluginState, { label: string; status: string; next: string }> = {
  keys: { label: "Needs a key", status: "failing", next: "Paste its keys below." },
  settings: { label: "Needs a setting", status: "failing", next: "Fill in its settings below." },
  check: { label: "Not started yet", status: "unset", next: "Start it once, so you can see which tools it offers." },
  approve: { label: "Waiting for you", status: "review", next: "Tick what it may do, then approve." },
  changed: { label: "Stopped: it changed", status: "failing", next: "It no longer offers what you approved. Look at what is marked and approve again, or remove it." },
  broken: { label: "Stopped: a problem", status: "failing", next: "Baton could not use what it offers now. Check it again after its author has fixed it, or remove it." },
  off: { label: "Off", status: "unset", next: "Your approval is kept. Turn it on to use it again." },
  on: { label: "On", status: "ok", next: "" },
  ready: { label: "Ready", status: "ok", next: "Nothing of it runs or reaches an agent by itself." },
};

const KINDS: { kind: PluginKind; label: string; ref: string; version?: string; hint: string }[] = [
  { kind: "url", label: "Address", ref: "https://example.com/mcp", hint: "An MCP server somebody else runs. Baton connects to it." },
  { kind: "npm", label: "npm package", ref: "@scope/server-name", version: "1.4.2", hint: "Runs on this server, shut off from everything but the addresses you list." },
  { kind: "pypi", label: "PyPI package", ref: "mcp-server-name", version: "1.4.2", hint: "Runs on this server, shut off from everything but the addresses you list." },
  {
    kind: "git",
    label: "Git repository",
    ref: "https://github.com/owner/plugin.git",
    version: "full 40-character commit id",
    hint: "A repository with a baton-plugin.toml or a SKILL.md. You see which keys and addresses it needs before anything runs.",
  },
];

const OFFERS: Record<string, string> = { tools: "Tools for agents", tasks: "Proposes tasks", notifications: "Carries notifications", skills: "Guides for agents", routines: "Routine templates" };

const words = (s: string) => s.split(/[\s,]+/).filter(Boolean);

function Add({ programs, act }: { programs: boolean; act: Act }) {
  const [kind, setKind] = useState<PluginKind>("url");
  const [f, setF] = useState({ ref: "", version: "", name: "", hosts: "", keys: "", args: "", header: "Authorization", value: "", path: "" });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const k = KINDS.find((x) => x.kind === kind)!;
  const set = (key: keyof typeof f) => (e: { target: { value: string } }) => setF((p) => ({ ...p, [key]: e.target.value }));
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    const body: PluginInstall = { kind, ref: f.ref.trim() };
    if (kind !== "url") body.version = f.version.trim();
    if (kind !== "git") {
      body.name = f.name.trim();
      body.keys = words(f.keys);
    }
    if (kind === "git" && f.path.trim()) body.path = f.path.trim();
    if (kind === "url" && f.value.trim()) body.headers = { [f.header.trim()]: f.value.trim() };
    if (kind === "npm" || kind === "pypi") {
      body.hosts = words(f.hosts);
      body.args = words(f.args);
    }
    try {
      await act(() => api.installPlugin(body));
      setF({ ref: "", version: "", name: "", hosts: "", keys: "", args: "", header: "Authorization", value: "", path: "" });
    } catch (err) {
      setError(errText(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <section className="card ap-card" aria-label="Add a plugin">
      <h2>Add a plugin</h2>
      <div className="pl-kinds" role="group" aria-label="Kind of plugin">
        {KINDS.map((x) => (
          <button key={x.kind} type="button" className={`btn btn--sm${x.kind === kind ? " btn--primary" : ""}`} aria-pressed={x.kind === kind} disabled={!programs && (x.kind === "npm" || x.kind === "pypi")} onClick={() => setKind(x.kind)}>
            {x.label}
          </button>
        ))}
      </div>
      <p className="ap-note muted">{k.hint}</p>
      {!programs && <p className="ap-note muted">Packages and other programs need the plugin slots of the server: run Baton&apos;s installer there once.</p>}
      <form className="pl-form" onSubmit={(e) => void submit(e)}>
        <label className="ap-field">
          <span>{kind === "url" || kind === "git" ? "Address" : "Package"}</span>
          <input className="field" value={f.ref} required placeholder={k.ref} onChange={set("ref")} />
        </label>
        {k.version && (
          <label className="ap-field">
            <span>{kind === "git" ? "Commit" : "Version"}</span>
            <input className="field" value={f.version} required placeholder={k.version} onChange={set("version")} />
          </label>
        )}
        {kind === "git" && (
          <label className="ap-field">
            <span>Folder in it (optional)</span>
            <input className="field" value={f.path} placeholder="plugins/weather" onChange={set("path")} />
          </label>
        )}
        {kind !== "git" && (
          <>
            <label className="ap-field">
              <span>Name in Baton</span>
              <input className="field" value={f.name} required pattern="[a-z0-9\-]+" placeholder="weather" title="Small letters, digits and single dashes" onChange={set("name")} />
            </label>
            <label className="ap-field">
              <span>Names of its keys (optional)</span>
              <input className="field" value={f.keys} placeholder="API_TOKEN" onChange={set("keys")} />
            </label>
          </>
        )}
        {kind === "url" && (
          <>
            <label className="ap-field">
              <span>Header (optional)</span>
              <input className="field" value={f.header} onChange={set("header")} />
            </label>
            <label className="ap-field">
              <span>Header value, with the key&apos;s name</span>
              <input className="field" value={f.value} placeholder="Bearer ${API_TOKEN}" onChange={set("value")} />
            </label>
          </>
        )}
        {(kind === "npm" || kind === "pypi") && (
          <>
            <label className="ap-field">
              <span>Addresses it may reach</span>
              <input className="field" value={f.hosts} placeholder="api.example.com" onChange={set("hosts")} />
            </label>
            <label className="ap-field">
              <span>Arguments (optional)</span>
              <input className="field" value={f.args} onChange={set("args")} />
            </label>
          </>
        )}
        <div className="ap-row pl-wide">
          <button type="submit" className="btn btn--primary" disabled={busy}>
            {busy ? "Adding…" : "Add"}
          </button>
          <span className="muted ap-note">Adding starts nothing and allows nothing. Never type a key here; you paste it in the next step.</span>
        </div>
      </form>
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
    </section>
  );
}

/** The public list, built into Baton. Adding from it is the same as typing the address: nothing starts. */
function PublicList({ view, act }: { view: PluginsView; act: Act }) {
  const [busy, setBusy] = useState("");
  const [error, setError] = useState<string | null>(null);
  if (view.list.length === 0) return null;
  const add = async ({ offers, ...src }: PluginListed) => {
    void offers; // only for show
    setBusy(src.name);
    setError(null);
    try {
      await act(() => api.installPlugin(src));
    } catch (e) {
      setError(errText(e));
    } finally {
      setBusy("");
    }
  };
  return (
    <section className="card ap-card" aria-label="Public list">
      <h2>From the public list</h2>
      <p className="ap-note muted">Baton checked only the format of these entries. Nobody vouches for their code.</p>
      <ul className="pl-tools">
        {view.list.map((l) => {
          const have = view.plugins.some((p) => p.name === l.name);
          return (
            <li key={l.name} className="pl-listed">
              <div>
                <strong>{l.name}</strong> <span className="muted ap-note">{l.offers.map((o) => OFFERS[o] ?? o).join(", ")}</span>
                <p className="ap-note pl-desc">{l.description}</p>
                <p className="ap-note muted mono pl-from">
                  {l.ref}
                  {l.path && `, ${l.path}`}
                </p>
              </div>
              <button type="button" className="btn btn--sm" disabled={have || busy !== ""} aria-label={have ? `${l.name} is added` : `Add ${l.name}`} onClick={() => void add(l)}>
                {have ? "Added" : busy === l.name ? "Adding…" : "Add"}
              </button>
            </li>
          );
        })}
      </ul>
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
    </section>
  );
}

/** The whole text of one skill, read when it is opened. */
function SkillText({ id, name }: { id: number; name: string }) {
  const [open, setOpen] = useState(false);
  return (
    <details onToggle={(e) => setOpen(e.currentTarget.open)}>
      <summary className="muted">Read it</summary>
      {open && <SkillFiles id={id} name={name} />}
    </details>
  );
}

function SkillFiles({ id, name }: { id: number; name: string }) {
  const q = useQuery(() => api.pluginSkills(id), [id]);
  const s = q.data?.skills.find((x) => x.name === name);
  if (q.error) return <p className="error-note">{q.error}</p>;
  if (!s) return <p className="ap-note muted">{q.data ? "Its text is missing. Remove the plugin and add it again." : "Loading…"}</p>;
  const files = Object.entries(s.files).sort(([a], [b]) => (a === "SKILL.md" ? -1 : b === "SKILL.md" ? 1 : a.localeCompare(b)));
  return (
    <>
      {files.map(([file, text]) => (
        <div key={file}>
          <p className="ap-note mono">{file}</p>
          <pre className="pl-schema">{text}</pre>
        </div>
      ))}
      {s.left_out && <p className="ap-note muted">Agents do not get: {s.left_out.join(", ")}</p>}
    </>
  );
}

function KeyRow({ p, name, help, isSet, act }: { p: PluginView; name: string; help?: string; isSet: boolean; act: Act }) {
  const [value, setValue] = useState("");
  const [error, setError] = useState<string | null>(null);
  return (
    <form
      className="ap-row"
      onSubmit={(e) => {
        e.preventDefault();
        setError(null);
        act(() => api.setPluginKey(p.id, name, value)).then(
          () => setValue(""),
          (err: unknown) => setError(errText(err)),
        );
      }}
    >
      <span className="mono">{name}</span>
      <span className="pill" data-status={isSet ? "ok" : "failing"}>
        {isSet ? "Set" : "Missing"}
      </span>
      <input
        className="field pl-key"
        type="password"
        autoComplete="off"
        aria-label={`${name} of ${p.name}`}
        placeholder={isSet ? "Paste a new one to replace it" : "Paste it"}
        value={value}
        onChange={(e) => setValue(e.target.value)}
      />
      <button type="submit" className="btn btn--sm" disabled={!value.trim()} aria-label={`Save ${name} of ${p.name}`}>
        Save
      </button>
      {help && <span className="muted ap-note">{help}</span>}
      {error && (
        <span className="error-note" role="alert">
          {error}
        </span>
      )}
    </form>
  );
}

/** One plain setting; `project` is "" for one of the whole plugin. */
function SettingRow({ p, s, project, where, act }: { p: PluginView; s: PluginView["settings"][number]; project: string; where: string; act: Act }) {
  const now = s.values[project] ?? "";
  const [value, setValue] = useState(now);
  const [error, setError] = useState<string | null>(null);
  return (
    <form
      className="ap-row"
      onSubmit={(e) => {
        e.preventDefault();
        setError(null);
        act(() => api.setPluginSetting(p.id, s.name, project, value.trim())).catch((err: unknown) => setError(errText(err)));
      }}
    >
      <span className="mono">{s.name}</span>
      {!now && (
        <span className="pill" data-status="failing">
          Missing
        </span>
      )}
      <input className="field pl-key" aria-label={`${s.name} of ${where}`} value={value} onChange={(e) => setValue(e.target.value)} />
      <button type="submit" className="btn btn--sm" disabled={value.trim() === now} aria-label={`Save ${s.name} of ${where}`}>
        Save
      </button>
      {s.description && <span className="muted ap-note">{s.description}</span>}
      {error && (
        <span className="error-note" role="alert">
          {error}
        </span>
      )}
    </form>
  );
}

/** Runs a part once without consequences: a test message, or what a trigger would file. */
function Try({ label, ariaLabel, go, said }: { label: string; ariaLabel: string; go: () => Promise<{ titles: string[] }>; said: (titles: string[]) => string }) {
  const [busy, setBusy] = useState(false);
  const [out, setOut] = useState<{ text: string; bad: boolean } | null>(null);
  return (
    <>
      <button
        type="button"
        className="btn btn--sm"
        disabled={busy}
        aria-label={ariaLabel}
        onClick={() => {
          setBusy(true);
          setOut(null);
          go()
            .then(
              (r) => setOut({ text: said(r.titles), bad: false }),
              (e: unknown) => setOut({ text: errText(e), bad: true }),
            )
            .finally(() => setBusy(false));
        }}
      >
        {busy ? "Trying…" : label}
      </button>
      {out && (
        <span className={out.bad ? "error-note" : "ap-note pl-said"} role={out.bad ? "alert" : "status"}>
          {out.text}
        </span>
      )}
    </>
  );
}

function Approve({ p, act }: { p: PluginView; act: Act }) {
  // Nothing is ticked for a tool the owner has not approved in exactly this form.
  const [picked, setPicked] = useState<Set<string>>(() => new Set(p.tools.filter((t) => t.allowed && !t.new).map((t) => t.name)));
  const [channel, setChannel] = useState(p.channel?.allowed ?? false);
  const [trigger, setTrigger] = useState(p.trigger?.allowed ?? false);
  const before = p.approved_at !== undefined;
  const chosen = p.tools.filter((t) => picked.has(t.name));
  const tools = chosen.filter((t) => !t.skill);
  const skills = chosen.filter((t) => t.skill);
  const parts = [
    tools.length > 0 && `${tools.length} ${tools.length === 1 ? "tool" : "tools"}`,
    skills.length > 0 && `${skills.length} ${skills.length === 1 ? "guide" : "guides"}`,
    channel && "notifications",
    trigger && "tasks",
  ].filter(Boolean);
  const does = [
    skills.length > 0 && `Agents in the projects you allow can then read ${skills.map((t) => t.skill).join(", ")} and follow it as advice.`,
    tools.length > 0 && `Agents in the projects you allow can then use ${tools.map((t) => t.name).join(", ")}. Whatever an agent sends it leaves Baton, and that can include the project's code.`,
    channel && "Baton's notifications then go through it too; its author's program reads them. Those about work projects say only \"Open Baton\".",
    trigger && `It can then propose tasks in the projects you allow, at most ${p.trigger?.per_day ?? 0} a day. They stay held until you release them.`,
  ].filter(Boolean);
  return (
    <div className="ap-card">
      <ul className="pl-tools" aria-label={`What ${p.name} can do`}>
        {p.channel && (
          <li>
            <label>
              <input type="checkbox" checked={channel} onChange={(e) => setChannel(e.target.checked)} />
              Carry Baton&apos;s notifications
            </label>
            <p className="ap-note muted pl-desc">
              Runs <span className="mono">{p.channel.command.join(" ")}</span> for every message.
            </p>
          </li>
        )}
        {p.trigger && (
          <li>
            <label>
              <input type="checkbox" checked={trigger} onChange={(e) => setTrigger(e.target.checked)} />
              Propose tasks
            </label>
            <p className="ap-note muted pl-desc">
              Runs <span className="mono">{p.trigger.command.join(" ")}</span> every {p.trigger.every}. Its tasks are held until you release them, at most {p.trigger.per_day} a day.
            </p>
          </li>
        )}
        {p.tools.map((t) => (
          <li key={t.name}>
            <label>
              <input
                type="checkbox"
                checked={picked.has(t.name)}
                onChange={(e) =>
                  setPicked((s) => {
                    const n = new Set(s);
                    if (e.target.checked) n.add(t.name);
                    else n.delete(t.name);
                    return n;
                  })
                }
              />
              {t.skill ? <span>Guide: {t.skill}</span> : <span className="mono">{t.name}</span>}
              {before && t.new && (
                <span className="pill" data-status="review">
                  New or changed
                </span>
              )}
              {!t.read_only && (
                <span className="pill" data-status="unset">
                  May change things
                </span>
              )}
            </label>
            {t.description && <p className="ap-note pl-desc">{t.description}</p>}
            {t.skill ? (
              <SkillText id={p.id} name={t.skill} />
            ) : (
              <details>
                <summary className="muted">What it takes</summary>
                <pre className="pl-schema">{t.schema}</pre>
              </details>
            )}
          </li>
        ))}
      </ul>
      <div className="ap-row">
        <ConfirmButton
          label={parts.length === 0 ? "Approve nothing" : `Approve ${parts.join(", ")}`}
          ariaLabel={`Approve ${p.name}`}
          title={`Allow ${p.name}?`}
          danger={false}
          disabled={parts.length === 0}
          sentence={`${does.join(" ")} Baton stops the plugin when what it offers changes. This needs a passkey check.`}
          confirmLabel="Approve"
          onConfirm={() => act(() => api.approvePlugin(p.id, p.digest, [...picked], channel, trigger))}
        />
        {p.tools.length > 0 && <span className="muted ap-note">Descriptions are the plugin&apos;s own words.{skills.length < p.tools.filter((t) => t.skill).length && " Read a guide before you tick it."}</span>}
      </div>
    </div>
  );
}

function Card({ p, view, act, ask }: { p: PluginView; view: PluginsView; act: Act; ask: Ask }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const st = STATE[p.state];
  const run = async (fn: () => Promise<PluginsView>) => {
    setBusy(true);
    setError(null);
    try {
      await act(fn);
    } catch (e) {
      setError(errText(e));
    } finally {
      setBusy(false);
    }
  };
  const decided = p.state === "on" || p.state === "off";
  const hasTools = p.command.length > 0 || p.kind === "url";
  const forAgents = hasTools || p.tools.length > 0;
  const program = p.tools.filter((t) => !t.skill);
  const guides = p.tools.filter((t) => t.skill);
  const allowed = (ts: typeof p.tools) => ts.filter((t) => t.allowed && !t.new).length;
  const perProject = p.settings.filter((s) => s.per_project);
  const inProjects = view.projects.filter((x) => p.projects.includes(x.id));
  const offers = [
    program.length > 0 && `${program.length} ${program.length === 1 ? "tool" : "tools"}, ${allowed(program)} allowed`,
    guides.length > 0 && `${guides.length} ${guides.length === 1 ? "guide" : "guides"}, ${allowed(guides)} allowed`,
    p.channel && `notifications ${p.channel.allowed ? "allowed" : "not allowed"}`,
    p.trigger && `proposing tasks ${p.trigger.allowed ? "allowed" : "not allowed"}`,
  ].filter(Boolean);
  return (
    <li className="card ap-card" data-testid="plugin" data-plugin={p.name}>
      <div className="ap-row">
        <h2>{p.name}</h2>
        <span className="pill" data-status={st.status} data-testid="plugin-state">
          {st.label}
        </span>
        <span className="ap-row ap-row--end">
          {p.state === "on" && (
            <button type="button" className="btn btn--sm" disabled={busy} aria-label={`Turn off ${p.name}`} onClick={() => void run(() => api.pluginOn(p.id, false))}>
              Turn off
            </button>
          )}
          {p.state === "off" && (
            <button type="button" className="btn btn--sm" disabled={busy} aria-label={`Turn on ${p.name}`} onClick={() => void run(() => api.pluginOn(p.id, true))}>
              Turn on
            </button>
          )}
          {hasTools && p.state !== "keys" && p.state !== "settings" && (
            <button
              type="button"
              className={`btn btn--sm${p.state === "check" ? " btn--primary" : ""}`}
              disabled={busy}
              aria-label={`${p.state === "check" ? "Start" : "Check"} ${p.name}`}
              onClick={() => void run(() => api.checkPlugin(p.id))}
            >
              {busy ? "Working…" : p.state === "check" ? "Start it once" : "Check again"}
            </button>
          )}
          <ConfirmButton
            label="Remove"
            ariaLabel={`Remove ${p.name}`}
            title={`Remove ${p.name}?`}
            sentence="Whatever it did stops at once. Baton deletes its keys, your approval and its downloaded files. What it wrote in its own slot stays there until another plugin takes the slot."
            confirmLabel="Remove the plugin"
            onConfirm={() => act(() => api.removePlugin(p.id))}
          />
        </span>
      </div>
      {st.next && <p className="ap-note">{st.next}</p>}
      {p.problem && <p className="error-note">{p.problem}</p>}
      {p.description && <p className="ap-note muted">{p.description}</p>}
      <dl className="pl-facts">
        <dt>From</dt>
        <dd className="mono">
          {p.ref}
          {p.version && ` @ ${p.version}`}
          {p.path && `, folder ${p.path}`}
        </dd>
        <dt>May reach</dt>
        <dd className="mono">{p.hosts.length ? p.hosts.join(", ") : "nothing"}</dd>
        {p.command.length > 0 && (
          <>
            <dt>Runs</dt>
            <dd className="mono">{p.command.join(" ")}</dd>
          </>
        )}
        {p.approved_at && (
          <>
            <dt>Approved</dt>
            <dd>
              {timeAgo(p.approved_at)}
              {p.approved_by ? ` by ${p.approved_by}` : ""}
            </dd>
          </>
        )}
      </dl>
      {p.keys.map((k) => (
        <KeyRow key={k.name} p={p} name={k.name} help={k.description} isSet={k.set} act={act} />
      ))}
      {p.settings
        .filter((s) => !s.per_project)
        .map((s) => (
          <SettingRow key={s.name} p={p} s={s} project="" where={p.name} act={act} />
        ))}
      {p.channel?.allowed && p.state === "on" && (
        <div className="ap-row">
          <span>Notifications</span>
          {p.channel.last_at && !p.channel.error && <span className="muted ap-note">Last message {timeAgo(p.channel.last_at)}</span>}
          {p.channel.error && <span className="error-note">Last message failed: {p.channel.error}</span>}
          <Try label="Send a test" ariaLabel={`Send a test through ${p.name}`} go={() => ask(() => api.tryPluginChannel(p.id))} said={() => "It took the message. Check that it arrived."} />
        </div>
      )}
      {p.routines.length > 0 && (
        <p className="ap-note">
          Routine templates: {p.routines.join(", ")}. Pick one under <a href="#/routines">Routines</a>, New routine.
        </p>
      )}
      {decided && (forAgents || p.trigger) && (
        <fieldset className="pl-projects">
          <legend>{!forAgents ? "Projects it may propose tasks in" : p.trigger ? "Projects whose agents may use it, and where it may propose tasks" : "Projects whose agents may use it"}</legend>
          {view.projects.length === 0 && <p className="ap-note muted">No project on this server can use plugins.</p>}
          {view.projects.map((x) => (
            <label key={x.id}>
              <input type="checkbox" disabled={busy} checked={p.projects.includes(x.id)} onChange={(e) => void run(() => api.pluginProject(p.id, x.id, e.target.checked))} />
              {x.name}
            </label>
          ))}
        </fieldset>
      )}
      {p.trigger?.allowed &&
        decided &&
        inProjects.map((x) => {
          const run = p.trigger?.runs[x.id];
          const ready = perProject.every((s) => s.values[x.id]);
          return (
            <div key={x.id} className="pl-watch" role="group" aria-label={`${p.name} in ${x.name}`}>
              <div className="ap-row">
                <strong>{x.name}</strong>
                {!ready && <span className="ap-note muted">Starts when its settings are filled in.</span>}
                {ready && !run && <span className="ap-note muted">Has not run yet.</span>}
                {run?.at && !run.error && <span className="ap-note muted">Last run {timeAgo(run.at)}</span>}
                {run?.error && <span className="error-note">Last run failed: {run.error}</span>}
                {ready && p.state === "on" && (
                  <Try
                    label="Show what it would file"
                    ariaLabel={`Show what ${p.name} would file in ${x.name}`}
                    go={() => ask(() => api.tryPluginTrigger(p.id, x.id))}
                    said={(t) => (t.length === 0 ? "Nothing new. It works." : `${t.length} new, nothing filed yet:\n${t.slice(0, 10).join("\n")}`)}
                  />
                )}
              </div>
              {perProject.map((s) => (
                <SettingRow key={s.name} p={p} s={s} project={x.id} where={x.name} act={act} />
              ))}
            </div>
          );
        })}
      {offers.length > 0 && p.state !== "keys" && p.state !== "settings" && p.state !== "check" && (
        <details open={!decided}>
          <summary>
            What it may do: {offers.join("; ")}
          </summary>
          <Approve key={p.digest + (p.approved_at ?? "")} p={p} act={act} />
        </details>
      )}
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
    </li>
  );
}

export function Plugins() {
  const q = useQuery(() => api.plugins(), []);
  const [latest, setLatest] = useState<PluginsView | null>(null);
  const [asking, setAsking] = useState(false);
  const view = latest ?? q.data;
  const ask: Ask = (fn) => withStepUp(fn, setAsking);
  const act: Act = async (fn) => setLatest(await ask(fn));
  if (q.error && !view)
    return (
      <div className="view">
        <p className="error-note" role="alert">
          {q.error}
        </p>
      </div>
    );
  if (q.loading && !view)
    return (
      <div className="view">
        <div className="skeleton" style={{ height: 160 }} />
      </div>
    );
  if (!view)
    return (
      <div className="view">
        <p className="empty">Plugins run on a Baton server with agent tools on.</p>
      </div>
    );
  return (
    <div className="view">
      <div className="view-head">
        <div>
          <h1>Plugins</h1>
          <p>
            A plugin gives agents more tools and guides, proposes tasks or carries notifications. It never sees your notes or repositories, and agents never see its keys. What an agent sends it does leave Baton. Tasks tagged
            security or prod and work projects never get plugins.
          </p>
        </div>
      </div>
      <div className="ap-grid">
        {asking && (
          <p className="ap-note" role="status">
            Confirm with your passkey…
          </p>
        )}
        {view.plugins.length > 0 && (
          <ul className="ap-pick pl-list" aria-label="Plugins">
            {view.plugins.map((p) => (
              <Card key={p.id} p={p} view={view} act={act} ask={ask} />
            ))}
          </ul>
        )}
        <PublicList view={view} act={act} />
        <Add programs={view.programs} act={act} />
      </div>
    </div>
  );
}
