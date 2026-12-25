import { useState, type FormEvent } from "react";
import { api, type PluginInstall, type PluginKind, type PluginState, type PluginView, type PluginsView } from "../api";
import { ConfirmButton } from "../components/ConfirmButton";
import { timeAgo, useQuery } from "../lib";
import { withStepUp } from "../stepup";
import "./autopilot.css";
import "./plugins.css";

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));
type Act = (fn: () => Promise<PluginsView>) => Promise<void>;

const STATE: Record<PluginState, { label: string; status: string; next: string }> = {
  keys: { label: "Needs a key", status: "failing", next: "Paste its keys below." },
  check: { label: "Not started yet", status: "unset", next: "Start it once, so you can see which tools it offers." },
  approve: { label: "Waiting for you", status: "review", next: "Tick the tools agents may use, then approve." },
  changed: { label: "Stopped: it changed", status: "failing", next: "It no longer offers what you approved. Look at the marked tools and approve again, or remove it." },
  broken: { label: "Stopped: a problem", status: "failing", next: "Baton could not use what it offers now. Check it again after its author has fixed it, or remove it." },
  off: { label: "Off", status: "unset", next: "Your approval is kept. Turn it on to let agents use it again." },
  on: { label: "On", status: "ok", next: "" },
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
    hint: "A repository with a baton-plugin.toml. It says itself which keys and addresses it needs; you see them before anything runs.",
  },
];

const words = (s: string) => s.split(/[\s,]+/).filter(Boolean);

function Add({ programs, act }: { programs: boolean; act: Act }) {
  const [kind, setKind] = useState<PluginKind>("url");
  const [f, setF] = useState({ ref: "", version: "", name: "", hosts: "", keys: "", args: "", header: "Authorization", value: "" });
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
    if (kind === "url" && f.value.trim()) body.headers = { [f.header.trim()]: f.value.trim() };
    if (kind === "npm" || kind === "pypi") {
      body.hosts = words(f.hosts);
      body.args = words(f.args);
    }
    try {
      await act(() => api.installPlugin(body));
      setF({ ref: "", version: "", name: "", hosts: "", keys: "", args: "", header: "Authorization", value: "" });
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
          <button key={x.kind} type="button" className={`btn btn--sm${x.kind === kind ? " btn--primary" : ""}`} aria-pressed={x.kind === kind} disabled={!programs && x.kind !== "url"} onClick={() => setKind(x.kind)}>
            {x.label}
          </button>
        ))}
      </div>
      <p className="ap-note muted">{k.hint}</p>
      {!programs && <p className="ap-note muted">Packages and repositories need the plugin slots of the server: run Baton&apos;s installer there once.</p>}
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

function Tools({ p, act }: { p: PluginView; act: Act }) {
  // Nothing is ticked for a tool the owner has not approved in exactly this form.
  const [picked, setPicked] = useState<Set<string>>(() => new Set(p.tools.filter((t) => t.allowed && !t.new).map((t) => t.name)));
  const before = p.approved_at !== undefined;
  return (
    <div className="ap-card">
      <ul className="pl-tools" aria-label={`Tools of ${p.name}`}>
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
              <span className="mono">{t.name}</span>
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
            <details>
              <summary className="muted">What it takes</summary>
              <pre className="pl-schema">{t.schema}</pre>
            </details>
          </li>
        ))}
      </ul>
      <div className="ap-row">
        <ConfirmButton
          label={picked.size === 0 ? "Approve no tool" : `Approve ${picked.size} ${picked.size === 1 ? "tool" : "tools"}`}
          ariaLabel={`Approve the tools of ${p.name}`}
          title={`Let agents use ${p.name}?`}
          danger={false}
          disabled={picked.size === 0}
          sentence={`Agents in the projects you allow can then use ${[...picked].join(", ")}. Whatever an agent sends it leaves Baton, and that can include the project's code. Baton stops the plugin when its tools change. This needs a passkey check.`}
          confirmLabel="Approve"
          onConfirm={() => act(() => api.approvePlugin(p.id, p.digest, [...picked]))}
        />
        <span className="muted ap-note">Descriptions are the plugin&apos;s own words.</span>
      </div>
    </div>
  );
}

function Card({ p, view, act }: { p: PluginView; view: PluginsView; act: Act }) {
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
          {p.state !== "keys" && (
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
            sentence="Agents lose its tools at once. Baton deletes its keys, your approval and its downloaded files. What it wrote in its own slot stays there until another plugin takes the slot."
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
      {decided && (
        <fieldset className="pl-projects">
          <legend>Projects whose agents may use it</legend>
          {view.projects.length === 0 && <p className="ap-note muted">No project on this server can use plugins.</p>}
          {view.projects.map((x) => (
            <label key={x.id}>
              <input type="checkbox" disabled={busy} checked={p.projects.includes(x.id)} onChange={(e) => void run(() => api.pluginProject(p.id, x.id, e.target.checked))} />
              {x.name}
            </label>
          ))}
        </fieldset>
      )}
      {p.tools.length > 0 && p.state !== "keys" && (
        <details open={!decided}>
          <summary>
            {p.tools.length} {p.tools.length === 1 ? "tool" : "tools"}, {p.tools.filter((t) => t.allowed && !t.new).length} allowed
          </summary>
          <Tools key={p.digest + (p.approved_at ?? "")} p={p} act={act} />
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
  const act: Act = async (fn) => setLatest(await withStepUp(fn, setAsking));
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
            A plugin gives agents more tools. They reach it only through Baton: they never see its keys, and it never sees your notes or repositories. What an agent sends it does leave Baton. Tasks tagged security or
            prod and work projects never get plugins.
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
              <Card key={p.id} p={p} view={view} act={act} />
            ))}
          </ul>
        )}
        <Add programs={view.programs} act={act} />
      </div>
    </div>
  );
}
