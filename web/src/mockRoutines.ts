// In-memory mock of /api/routines (T-45) for UI work without the Go server. Writes mutate the state.
// `?routines=busy` mimics an agent that has no free slot: Run now answers 409 and records a skipped firing.
// `?routines=nopasskey` mimics a server-role session that did not sign in with a passkey: changes answer 403.

import type { Routine, RoutineInput, RoutineRun, RoutinesView } from "./api";

const MIN = 60_000;
const HOUR = 60 * MIN;
const iso = (msAgo: number) => new Date(Date.now() - msAgo).toISOString();
const inFuture = (ms: number) => new Date(Date.now() + ms).toISOString();

class RoutinesMockError extends Error {
  readonly status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

const params = typeof window !== "undefined" ? new URLSearchParams(window.location.search) : new URLSearchParams();
const server = params.get("role") === "server";
const noPasskey = params.get("routines") === "nopasskey";
const busy = params.get("routines") === "busy";
// `?routines=crowded` adds two planners that start at 08:00 like an older one: Spread has work to do.
const crowded = params.get("routines") === "crowded";
// a satellite has no routines: the server runs them
const satellite = !server && params.get("sat") === "1";

const PROJECTS = [
  { id: "p-trading", name: "trading-bot" },
  { id: "p-alpha", name: "alpha" },
  { id: "p-held", name: "held-project", held: true },
  { id: "p-shop", name: "shop", quiet: true },
];

const TEMPLATES: RoutinesView["templates"] = [
  {
    plugin: "housekeeping",
    input: {
      name: "Outdated dependencies", kind: "report", project_id: "", schedule: { kind: "weekly", time: "07:00", weekday: 1 }, size: "s", model: "", instructions: "List the direct dependencies that are outdated, the worst first.",
      ready_target: 0, max_new: 0, autostart: false, max_size: "m", cap_run_usd: 0, cap_day_usd: 0,
    },
  },
];

const run = (id: number, o: Partial<RoutineRun>): RoutineRun => ({
  id,
  state: "done",
  origin: "schedule",
  started: iso(2 * HOUR),
  ended: iso(2 * HOUR - 4 * MIN),
  usd: 0,
  ...o,
});

const text = (s: Routine["schedule"]): string => {
  const days = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];
  if (s.kind === "daily") return `daily at ${s.time}`;
  if (s.kind === "weekly") return `${days[s.weekday ?? 0]}s at ${s.time}`;
  return `hourly, ${s.time} to ${s.to}`;
};

let nextId = 4;
let nextRunId = 10;
let routines: Routine[] = [
  {
    id: 1,
    name: "Daily digest",
    builtin: "digest",
    kind: "digest",
    schedule: { kind: "daily", time: "20:00" },
    schedule_text: "daily at 20:00",
    size: "s",
    cap_run_usd: 0,
    cap_day_usd: 0,
    paused: !server,
    next_run: server ? inFuture(3 * HOUR) : null,
    last: [run(1, { origin: "schedule", started: iso(20 * HOUR), ended: iso(20 * HOUR), result: "Daily digest\nWaiting for review: 1\nBlocked or failed runs: 0\nOpen decisions: 2\nSpent today: $1.42\nMac: online" })],
  },
  {
    id: 2,
    name: "Weekly research",
    kind: "report",
    project_id: "p-trading",
    project: "trading-bot",
    schedule: { kind: "weekly", time: "10:00", weekday: 6 },
    schedule_text: "Saturdays at 10:00",
    size: "m",
    instructions: "Read-only: what changed in the demo account this week.",
    cap_run_usd: 3,
    cap_day_usd: 6,
    paused: false,
    next_run: inFuture(30 * HOUR),
    last: [run(2, { usd: 0.88, result: "Weekly research\nThe demo account closed the week flat. Two trades breached the daily loss rule in paper mode." })],
  },
  {
    id: 3,
    name: "Backlog planner",
    kind: "plan",
    project_id: "p-alpha",
    project: "alpha",
    schedule: { kind: "hourly", time: "06:15", to: "23:15" },
    schedule_text: "hourly, 06:15 to 23:15",
    size: "s",
    ready_target: 3,
    max_new: 2,
    max_size: "m",
    cap_run_usd: 0,
    cap_day_usd: 4,
    paused: false,
    next_run: inFuture(20 * MIN),
    last: [run(3, { usd: 0.21, filed: "Add retry to the export; Document the config keys", result: "Filed 2 tasks." })],
  },
];

if (crowded) {
  for (const [id, name, proj] of [
    [4, "Autopilot plan: alpha", "p-alpha"],
    [5, "Autopilot plan: trading-bot", "p-trading"],
    [6, "Autopilot plan: tools", "p-alpha"],
  ] as const) {
    routines.push({
      id,
      name,
      kind: "plan",
      project_id: proj,
      project: proj.slice(2),
      schedule: { kind: "daily", time: "08:00" },
      schedule_text: "daily at 08:00",
      size: "m",
      ready_target: 3,
      max_new: 2,
      max_size: "m",
      cap_run_usd: 2,
      cap_day_usd: 4,
      paused: false,
      next_run: inFuture(2 * HOUR),
      last: [],
    });
  }
  nextId = 7;
}

/** what Spread would move: every planner but the first off a shared daily or weekly start time */
function spreadPlan(): { changes: { routine_id: number; name: string; project_id: string; from: string; to: string; describe: string; paused: boolean }[]; digest: string } {
  const plans = routines.filter((r) => r.kind === "plan" && !r.builtin && (r.schedule.kind === "daily" || r.schedule.kind === "weekly")).sort((a, b) => a.id - b.id);
  const used = new Set(plans.map((r) => r.schedule.time));
  const first = new Set<string>();
  const changes = [];
  for (const r of plans) {
    if (!first.has(r.schedule.time)) {
      first.add(r.schedule.time);
      continue;
    }
    let to = "06:00";
    for (let m = 6 * 60; m < 10 * 60; m += 5) {
      const t = `${String(Math.floor(m / 60)).padStart(2, "0")}:${String(m % 60).padStart(2, "0")}`;
      if (!used.has(t)) {
        to = t;
        break;
      }
    }
    used.add(to);
    changes.push({ routine_id: r.id, name: r.name, project_id: r.project_id ?? "", from: r.schedule.time, to, describe: text({ ...r.schedule, time: to }), paused: r.paused });
  }
  return { changes, digest: changes.map((c) => `${c.routine_id}:${c.from}>${c.to}`).join(";") };
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const find = (id: string | undefined): Routine => {
  const r = routines.find((x) => String(x.id) === id);
  if (!r) throw new RoutinesMockError(404, "routine not found");
  return r;
};
const needPasskey = () => {
  if (server && noPasskey)
    throw new RoutinesMockError(403, "changing routines needs a session signed in with a passkey: sign out and sign in again with your passkey");
};

function apply(r: Routine, b: RoutineInput): Routine {
  if (!b.name.trim()) throw new RoutinesMockError(400, "routine: a name is required");
  const proj = PROJECTS.find((p) => p.id === b.project_id);
  if (!proj) throw new RoutinesMockError(400, "routine: choose a tracked project");
  if (b.schedule.kind === "hourly" && !b.schedule.to) throw new RoutinesMockError(400, "routine: an hourly schedule needs an end time");
  return {
    ...r,
    name: b.name.trim(),
    kind: b.kind,
    project_id: proj.id,
    project: proj.name,
    quiet: proj.quiet,
    schedule: b.schedule,
    schedule_text: text(b.schedule),
    size: b.size,
    model: b.model || undefined,
    instructions: b.instructions || undefined,
    max_size: b.kind === "plan" ? b.max_size : undefined,
    ready_target: b.kind === "plan" ? b.ready_target : undefined,
    max_new: b.kind === "plan" ? b.max_new : undefined,
    autostart: b.kind === "plan" ? b.autostart : undefined,
    cap_run_usd: b.cap_run_usd,
    cap_day_usd: b.cap_day_usd,
  };
}

export async function routinesRoute(method: string, p: string[], b: Record<string, unknown>): Promise<unknown> {
  const [, , id, sub] = p;
  if (satellite) throw new RoutinesMockError(404, "not found");
  if (method === "GET" && !id) {
    const view: RoutinesView = { routines, projects: PROJECTS, passkey_needed: server, templates: server ? TEMPLATES : [] };
    return view;
  }
  if (id === "spread" && method === "GET") return spreadPlan();
  if (id === "spread" && method === "POST") {
    needPasskey();
    const pv = spreadPlan();
    if (!pv.digest || pv.digest !== b.digest) throw new RoutinesMockError(409, "routine: the routines changed since the preview; look at the preview again");
    for (const c of pv.changes) {
      routines = routines.map((x) => (x.id === c.routine_id ? { ...x, schedule: { ...x.schedule, time: c.to }, schedule_text: c.describe } : x));
    }
    return { moved: pv.changes.length };
  }
  if (method === "GET" && sub === "runs") return { runs: find(id).last };
  if (method === "POST" && !id) {
    needPasskey();
    if (routines.length >= 50) throw new RoutinesMockError(409, "routine: too many routines");
    const r = apply({ id: nextId++, name: "", kind: "report", schedule: { kind: "daily", time: "00:00" }, schedule_text: "", size: "m", cap_run_usd: 0, cap_day_usd: 0, paused: false, next_run: inFuture(HOUR), last: [] }, b as unknown as RoutineInput);
    routines = [...routines, r];
    return r;
  }
  if (method === "PUT" && id) {
    needPasskey();
    const cur = find(id);
    if (cur.builtin) {
      // the digest takes only its schedule
      const sched = (b as unknown as RoutineInput).schedule;
      const edited = { ...cur, schedule: sched, schedule_text: text(sched), next_run: cur.paused ? null : inFuture(HOUR) };
      routines = routines.map((x) => (x.id === edited.id ? edited : x));
      return edited;
    }
    const next = apply(cur, b as unknown as RoutineInput);
    routines = routines.map((x) => (x.id === next.id ? next : x));
    return next;
  }
  if (method === "POST" && sub === "pause") {
    needPasskey();
    const cur = find(id);
    const next = { ...cur, paused: b.paused === true, next_run: b.paused === true ? null : inFuture(HOUR) };
    routines = routines.map((x) => (x.id === next.id ? next : x));
    return next;
  }
  if (method === "DELETE" && id) {
    needPasskey();
    const cur = find(id);
    if (cur.builtin) throw new RoutinesMockError(409, "the built-in routine cannot be deleted");
    routines = routines.filter((x) => x.id !== cur.id);
    return { deleted: true };
  }
  if (method === "POST" && sub === "run") {
    const cur = find(id);
    if (cur.last[0]?.state === "running") throw new RoutinesMockError(409, "routine: it is already running");
    if (busy) {
      const skipped = run(nextRunId++, { state: "skipped", origin: "manual", started: iso(0), ended: iso(0), reason: "no free agent slot" });
      routines = routines.map((x) => (x.id === cur.id ? { ...x, last: [skipped, ...x.last].slice(0, 3) } : x));
      throw new RoutinesMockError(409, "routine: not started: no free agent slot");
    }
    const rid = nextRunId++;
    const started = run(rid, { state: "running", origin: "manual", started: iso(0), ended: null });
    routines = routines.map((x) => (x.id === cur.id ? { ...x, last: [started, ...x.last].slice(0, 3) } : x));
    // the run ends a moment later, with a text the way the real one would
    void sleep(700).then(() => {
      const done = run(rid, {
        origin: "manual",
        started: started.started,
        ended: iso(0),
        usd: cur.kind === "digest" ? 0 : 0.34,
        result: cur.kind === "plan" ? "Queue was full." : `${cur.name}\nManual run finished: nothing to report.`,
      });
      routines = routines.map((x) => (x.id === cur.id ? { ...x, last: x.last.map((l) => (l.id === rid ? done : l)) } : x));
    });
    return { started: true };
  }
  throw new RoutinesMockError(404, "not found");
}
