import { useEffect, useState, type FormEvent, type ReactNode } from "react";
import { api, type Routine, type RoutineInput, type RoutineRun, type RoutinesView, type RoutineScheduleKind, type Size } from "../api";
import { ConfirmButton } from "../components/ConfirmButton";
import { Reminders } from "../components/Reminders";
import { timeAgo, usd, useQuery } from "../lib";
import "./routines.css";

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

const WEEKDAYS = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];

const KIND_LABEL: Record<string, string> = { report: "Report", plan: "Plan", digest: "Digest", unused: "Check" };
const STATE_LABEL: Record<RoutineRun["state"], string> = { running: "Running", done: "Done", failed: "Failed", skipped: "Skipped" };
const ORIGIN_LABEL: Record<RoutineRun["origin"], string> = { schedule: "on schedule", missed: "missed, run late", manual: "run by hand" };

const blank = (): RoutineInput => ({
  name: "",
  kind: "report",
  project_id: "",
  schedule: { kind: "weekly", time: "10:00", weekday: 6 },
  size: "m",
  model: "",
  instructions: "",
  ready_target: 3,
  max_new: 2,
  autostart: false,
  max_size: "m",
  cap_run_usd: 0,
  cap_day_usd: 0,
});

const inputOf = (r: Routine): RoutineInput => ({
  name: r.name,
  kind: r.kind === "plan" ? "plan" : "report",
  project_id: r.project_id ?? "",
  schedule: { ...r.schedule },
  size: r.size,
  model: r.model ?? "",
  instructions: r.instructions ?? "",
  ready_target: r.ready_target || 3,
  max_new: r.max_new || 2,
  autostart: r.autostart ?? false,
  max_size: r.max_size ?? "m",
  cap_run_usd: r.cap_run_usd,
  cap_day_usd: r.cap_day_usd,
});

/** "never" is not true for a routine that has not fired yet: say what is. */
const nextText = (r: Routine): string => {
  if (r.paused) return "paused";
  if (!r.next_run) return "not scheduled";
  return `next ${new Date(r.next_run).toLocaleString([], { weekday: "short", hour: "2-digit", minute: "2-digit", day: "numeric", month: "numeric" })}`;
};

function RunLine({ run, now }: { run: RoutineRun; now: number }) {
  const when = run.ended ?? run.started;
  const body = run.result || run.reason || "";
  return (
    <li className="rtn-run" data-testid="routine-run" data-state={run.state}>
      <details>
        <summary>
          <span className="pill" data-status={run.state === "done" ? "ok" : run.state === "failed" ? "failing" : "unset"}>
            {STATE_LABEL[run.state]}
          </span>
          <span>{timeAgo(when, now)}</span>
          <span className="muted">{ORIGIN_LABEL[run.origin]}</span>
          {run.usd > 0 && <span className="muted">{usd(run.usd)}</span>}
          {run.filed && <span className="muted">filed: {run.filed}</span>}
        </summary>
        {body ? <pre className="rtn-text" data-testid="routine-result">{body}</pre> : <p className="muted">No text for this run.</p>}
      </details>
    </li>
  );
}

function Field({ label, children, hint }: { label: string; children: ReactNode; hint?: string }) {
  return (
    <label className="rtn-field">
      <span>{label}</span>
      {children}
      {hint && <span className="muted rtn-field__hint">{hint}</span>}
    </label>
  );
}

function RoutineForm({
  view,
  editing,
  onDone,
}: {
  view: RoutinesView;
  editing: Routine | null;
  onDone: () => void;
}) {
  const [f, setF] = useState<RoutineInput>(() => (editing ? inputOf(editing) : blank()));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const set = <K extends keyof RoutineInput>(k: K, v: RoutineInput[K]) => setF((p) => ({ ...p, [k]: v }));
  const setSched = (patch: Partial<RoutineInput["schedule"]>) => setF((p) => ({ ...p, schedule: { ...p.schedule, ...patch } }));
  const pickKind = (k: RoutineScheduleKind) =>
    setF((p) => ({
      ...p,
      schedule: k === "weekly" ? { kind: k, time: p.schedule.time, weekday: p.schedule.weekday ?? 6 } : k === "hourly" ? { kind: k, time: p.schedule.time, to: p.schedule.to || "23:15" } : { kind: k, time: p.schedule.time },
    }));
  const project = view.projects.find((p) => p.id === f.project_id);

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      if (editing) await api.updateRoutine(editing.id, f);
      else await api.createRoutine(f);
      onDone();
    } catch (err) {
      setError(errText(err));
    } finally {
      setBusy(false);
    }
  };

  // A built-in routine has no agent: only its time changes.
  if (editing?.builtin) {
    return (
      <form className="card rtn-form" onSubmit={(e) => void submit(e)} aria-label="Edit routine" data-testid="routine-form">
        <h2>Edit {editing.name}</h2>
        <div className="rtn-grid">
          <Field label={editing.builtin === "unused" ? "Check at" : "Send at"} hint={`dispatcher time zone, ${editing.schedule.kind === "weekly" ? "every week" : "every day"}`}>
            <input className="field" type="time" value={f.schedule.time} required onChange={(e) => setF((p) => ({ ...p, schedule: { ...p.schedule, time: e.target.value } }))} />
          </Field>
        </div>
        {error && (
          <p className="error-note" role="alert">
            {error}
          </p>
        )}
        <div className="rtn-actions">
          <button type="submit" className="btn btn--primary" disabled={busy}>
            Save
          </button>
          <button type="button" className="btn" onClick={onDone}>
            Cancel
          </button>
        </div>
      </form>
    );
  }

  return (
    <form className="card rtn-form" onSubmit={(e) => void submit(e)} aria-label={editing ? "Edit routine" : "New routine"} data-testid="routine-form">
      <h2>{editing ? `Edit ${editing.name}` : "New routine"}</h2>
      {!editing && view.templates.length > 0 && (
        <Field label="Start from" hint="A plugin's template fills the form. Read it and change what you like; nothing is saved yet.">
          <select
            className="field"
            defaultValue=""
            onChange={(e) => {
              const t = view.templates[Number(e.target.value)];
              setF((p) => ({ ...(e.target.value !== "" && t ? { ...blank(), ...t.input, ready_target: t.input.ready_target || 3, max_new: t.input.max_new || 2 } : blank()), project_id: p.project_id }));
            }}
          >
            <option value="">An empty form</option>
            {view.templates.map((t, i) => (
              <option key={`${t.plugin}/${t.input.name}`} value={i}>
                {t.input.name} ({t.plugin})
              </option>
            ))}
          </select>
        </Field>
      )}
      <div className="rtn-grid">
        <Field label="Name">
          <input className="field" value={f.name} maxLength={80} required onChange={(e) => set("name", e.target.value)} />
        </Field>
        <Field label="Kind" hint={f.kind === "report" ? "A read-only research report kept in Baton. Nothing is merged or pushed." : "Tops up the project's Ready queue; Baton files the tasks."}>
          <select className="field" value={f.kind} onChange={(e) => set("kind", e.target.value as "report" | "plan")}>
            <option value="report">Report</option>
            <option value="plan">Plan (keep Ready tasks)</option>
          </select>
        </Field>
        <Field label="Project">
          <select className="field" value={f.project_id} required onChange={(e) => set("project_id", e.target.value)}>
            <option value="">Choose a project</option>
            {view.projects.map((p) => (
              <option key={p.id} value={p.id}>
                {p.name}
              </option>
            ))}
          </select>
        </Field>
        <Field label="Repeats">
          <select className="field" value={f.schedule.kind} onChange={(e) => pickKind(e.target.value as RoutineScheduleKind)}>
            <option value="daily">Daily</option>
            <option value="weekly">Weekly</option>
            <option value="hourly">Hourly in a window</option>
          </select>
        </Field>
        {f.schedule.kind === "weekly" && (
          <Field label="On">
            <select className="field" value={f.schedule.weekday ?? 6} onChange={(e) => setSched({ weekday: Number(e.target.value) })}>
              {WEEKDAYS.map((d, i) => (
                <option key={d} value={i}>
                  {d}
                </option>
              ))}
            </select>
          </Field>
        )}
        <Field label={f.schedule.kind === "hourly" ? "From" : "At"} hint="dispatcher time zone">
          <input className="field" type="time" value={f.schedule.time} required onChange={(e) => setSched({ time: e.target.value })} />
        </Field>
        {f.schedule.kind === "hourly" && (
          <Field label="Until">
            <input className="field" type="time" value={f.schedule.to ?? ""} required onChange={(e) => setSched({ to: e.target.value })} />
          </Field>
        )}
        <Field label="Size" hint="Picks the engine and the default cost cap">
          <select className="field" value={f.size} onChange={(e) => set("size", e.target.value as Size)}>
            <option value="s">s</option>
            <option value="m">m</option>
            <option value="l">l</option>
          </select>
        </Field>
        <Field label="Model" hint="Empty: the size's model">
          <input className="field" value={f.model} maxLength={80} onChange={(e) => set("model", e.target.value)} />
        </Field>
        {f.kind === "plan" && (
          <>
            <Field label="Keep ready">
              <input className="field" type="number" min={1} max={10} value={f.ready_target} onChange={(e) => set("ready_target", Number(e.target.value))} />
            </Field>
            <Field label="At most new per run">
              <input className="field" type="number" min={1} max={5} value={f.max_new} onChange={(e) => set("max_new", Number(e.target.value))} />
            </Field>
            <Field label="Largest task size" hint="Bigger proposals are cut down to this">
              <select className="field" value={f.max_size} onChange={(e) => set("max_size", e.target.value as Size)}>
                <option value="s">s</option>
                <option value="m">m</option>
                <option value="l">l</option>
              </select>
            </Field>
          </>
        )}
        <Field label="Cap per run (USD)" hint="0: the size's cap">
          <input className="field" type="number" min={0} max={50} step="0.5" value={f.cap_run_usd} onChange={(e) => set("cap_run_usd", Number(e.target.value))} />
        </Field>
        <Field label="Cap per day (USD)" hint="0: only the global budget">
          <input className="field" type="number" min={0} max={200} step="0.5" value={f.cap_day_usd} onChange={(e) => set("cap_day_usd", Number(e.target.value))} />
        </Field>
      </div>
      <Field label="Instructions" hint={f.kind === "report" ? "What to research and how to report it" : "What kind of tasks to add (optional)"}>
        <textarea className="field rtn-textarea" rows={4} maxLength={4000} value={f.instructions} onChange={(e) => set("instructions", e.target.value)} />
      </Field>
      {f.kind === "plan" && (
        <label className="rtn-check">
          <input type="checkbox" checked={f.autostart} onChange={(e) => set("autostart", e.target.checked)} />
          <span>Tasks it files may start on their own (otherwise they wait for Run)</span>
        </label>
      )}
      {project?.quiet && <p className="muted">A Work project: this routine runs, but nothing about it is sent to Telegram.</p>}
      {project?.held && (
        <p className="muted" data-testid="routine-held-note">
          Agents held for this project: this {f.kind} runs anyway, it only reads.
          {f.kind === "plan" ? " The tasks it files still wait until the hold is released." : ""}
        </p>
      )}
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
      <div className="rtn-actions">
        <button type="submit" className="btn btn--primary" disabled={busy}>
          {editing ? "Save" : "Create routine"}
        </button>
        <button type="button" className="btn" onClick={onDone}>
          Cancel
        </button>
      </div>
    </form>
  );
}

function RoutineCard({ r, now, onEdit, reload }: { r: Routine; now: number; onEdit: () => void; reload: () => void }) {
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const act = async (what: string, fn: () => Promise<unknown>) => {
    setBusy(what);
    setError(null);
    try {
      await fn();
      reload();
    } catch (e) {
      setError(errText(e));
      reload(); // a refused run is recorded as skipped: show it
    } finally {
      setBusy(null);
    }
  };
  const builtin = !!r.builtin;
  return (
    <li className="card rtn-card" data-testid="routine" data-name={r.name} data-paused={r.paused}>
      <div className="rtn-head">
        <h2>{r.name}</h2>
        <span className="pill" data-status="unset">
          {KIND_LABEL[r.kind] ?? r.kind}
        </span>
        {r.paused && (
          <span className="pill" data-status="unset" data-testid="routine-paused">
            Paused
          </span>
        )}
        {r.quiet && <span className="badge">not sent to Telegram</span>}
      </div>
      <p className="muted rtn-meta">
        {r.project ? `${r.project} · ` : ""}
        {r.schedule_text} · {nextText(r)}
        {!builtin && ` · size ${r.size}`}
        {r.builtin === "unused" && " · asks you about projects nobody touched for 60 days, without an agent"}
        {r.kind === "plan" && ` · keeps ${r.ready_target} ready, at most ${r.max_new} new per run`}
        {(r.cap_run_usd > 0 || r.cap_day_usd > 0) && ` · caps ${r.cap_run_usd > 0 ? `${usd(r.cap_run_usd)}/run` : "size cap/run"}${r.cap_day_usd > 0 ? `, ${usd(r.cap_day_usd)}/day` : ""}`}
      </p>
      {r.instructions && <p className="rtn-instr">{r.instructions}</p>}
      {r.last.length === 0 ? (
        <p className="muted">No run yet.</p>
      ) : (
        <ul className="rtn-runs" aria-label={`Last runs of ${r.name}`}>
          {r.last.map((run) => (
            <RunLine key={run.id} run={run} now={now} />
          ))}
        </ul>
      )}
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
      <div className="rtn-actions">
        <button type="button" className="btn btn--sm" disabled={busy !== null} onClick={() => void act("run", () => api.runRoutine(r.id))}>
          Run now
        </button>
        <button type="button" className="btn btn--sm" disabled={busy !== null} onClick={() => void act("pause", () => api.pauseRoutine(r.id, !r.paused))}>
          {r.paused ? "Resume" : "Pause"}
        </button>
        <button type="button" className="btn btn--sm" onClick={onEdit}>
          Edit
        </button>
        {!builtin && (
          <>
            <ConfirmButton
              label="Delete"
              ariaLabel={`Delete ${r.name}`}
              title={`Delete ${r.name}?`}
              sentence="The routine and its run history are removed; tasks it filed stay."
              confirmLabel="Delete routine"
              onConfirm={async () => {
                await api.deleteRoutine(r.id);
                reload();
              }}
            />
          </>
        )}
      </div>
    </li>
  );
}

/** Spread (T-72): planners that share a start time move to free times between 06:00 and 09:55. */
function SpreadButton({ onDone }: { onDone: () => void }) {
  const q = useQuery(() => api.routineSpread(), []);
  const pv = q.data;
  if (!pv || pv.changes.length === 0) return null;
  const n = pv.changes.length;
  return (
    <ConfirmButton
      label={`Spread start times (${n})`}
      ariaLabel="Spread start times"
      title="Spread the planners' start times?"
      sentence={`${n} plan routine(s) start at the same time as another planner; each moves to a free start time between 06:00 and 09:55. Only the start time changes.`}
      confirmLabel={`Move ${n} routine(s)`}
      danger={false}
      small={false}
      onConfirm={async () => {
        await api.applyRoutineSpread(pv.digest);
        q.reload();
        onDone();
      }}
    >
      <ul className="rtn-spread" data-testid="routine-spread-preview">
        {pv.changes.map((c) => (
          <li key={c.routine_id}>
            {c.name}: {c.from} → {c.to}
            {c.paused ? " (paused)" : ""}
          </li>
        ))}
      </ul>
    </ConfirmButton>
  );
}

export function Routines() {
  const q = useQuery(() => api.routines(), []);
  const [form, setForm] = useState<{ editing: Routine | null } | null>(null);
  const [now, setNow] = useState(() => Date.now());
  const view = q.data ?? null;
  const running = !!view?.routines.some((r) => r.last[0]?.state === "running");
  const { reload } = q;
  // A run in progress is polled; the live bus does not carry routine events.
  useEffect(() => {
    if (!running) return;
    const t = window.setInterval(() => {
      setNow(Date.now());
      reload();
    }, 3000);
    return () => window.clearInterval(t);
  }, [running, reload]);

  return (
    <div className="view">
      <div className="view-head">
        <div>
          <h1>Routines</h1>
          <p>Scheduled agent work in the dispatcher's time zone ([dispatch] time_zone): reports and backlog planning per project, and the daily digest.</p>
        </div>
        {view && !form && (
          <div className="rtn-head-actions">
            <SpreadButton onDone={q.reload} />
            <button type="button" className="btn btn--primary" onClick={() => setForm({ editing: null })}>
              New routine
            </button>
          </div>
        )}
      </div>
      {q.error && !view && (
        <p className="error-note" role="alert">
          Could not load routines: {q.error}
        </p>
      )}
      {!view && !q.error && <div className="skeleton" style={{ height: 120 }} aria-hidden="true" />}
      {q.data === null && <p className="empty">This Baton has no routines.</p>}
      {view && (
        <>
          {view.passkey_needed && (
            <p className="muted" data-testid="routine-passkey-note">
              Creating, changing, pausing and deleting a routine needs a session signed in with a passkey. Run now does not.
            </p>
          )}
          {form && (
            <RoutineForm
              key={form.editing?.id ?? "new"}
              view={view}
              editing={form.editing}
              onDone={() => {
                setForm(null);
                q.reload();
              }}
            />
          )}
          {view.routines.length === 0 ? (
            <p className="empty">No routines yet.</p>
          ) : (
            <ul className="rtn-list" aria-label="Routines">
              {view.routines.map((r) => (
                <RoutineCard key={r.id} r={r} now={now} onEdit={() => setForm({ editing: r })} reload={q.reload} />
              ))}
            </ul>
          )}
        </>
      )}
      <Reminders />
    </div>
  );
}
