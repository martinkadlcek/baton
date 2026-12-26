// In-memory mock of the baton API for UI work without the Go server.
// Enabled by VITE_MOCK=1 or ?mock=1. Writes mutate the state so flows work end to end.

import { askRoute, type AskHooks } from "./mockAsk";
import type {
  AuthMe,
  Connector,
  Device,
  Home,
  PasskeyInfo,
  SyncStatus,
  ActivityEvent,
  ActivityKind,
  AgentSession,
  AgentState,
  AuditProposal,
  BrainEvent,
  BrainOp,
  BrainResponse,
  DispatchStatus,
  ProjectCoverage,
  QueuedItem,
  ReviewDetail,
  ReviewReady,
  ReviewQueue,
  ReviewQueueItem,
  QueueMergeResult,
  Run,
  Size,
  SystemStatus,
  WaitingSession,
  BacklogItem,
  CostBy,
  CostReport,
  CostRow,
  Decision,
  GatePolicy,
  GateRun,
  ItemStatus,
  KnowledgeProject,
  MacCommand,
  PlanLimitsResponse,
  ProjectListResponse,
  ProjectRow,
  PlanWait,
  Reminder,
  QueuedResponse,
  SpendingLimits,
  SpendingView,
  NewItemRequest,
  NewProject,
  Overview,
  Priority,
  ProjectDetail,
  ProjectStatus,
  Profile,
  TimelineDay,
  Tool,
  TopSession,
} from "./api";
import { enginesRoute } from "./mockEngines";
import { routinesRoute } from "./mockRoutines";
import { autopilotRoute, passkeyCheck, stepUpFinished } from "./mockAutopilot";
import { pluginsRoute } from "./mockPlugins";
import { graphRoute } from "./mockGraph";
import { metricsReport } from "./mockMetrics";
import { runHistoryRoute, runLogRoute } from "./mockRuns";

import { initialConnectors, setupRoute, type SetupMockState } from "./mockSetup";

export const mockEnabled: boolean =
  import.meta.env.VITE_MOCK === "1" ||
  (typeof window !== "undefined" && new URLSearchParams(window.location.search).get("mock") === "1");

/**
 * Mock role (stage 3): `?role=server` mimics a server-role instance (login, connectors,
 * devices, home badges, source labels); the default mimics a local-role server, where those
 * endpoints answer 404. `&session=1` starts signed in. Test hooks for login: code 123456 or
 * recovery code "abcd-efgh-ijkl" sign in, anything else is a 401, the fifth failure locks (429).
 * `&identity=passkey` mimics a server without Cloudflare Access (T-54): authenticator codes do not sign in.
 */
const params = typeof window !== "undefined" ? new URLSearchParams(window.location.search) : new URLSearchParams();
export const mockRole: "local" | "server" =
  (params.get("role") ?? import.meta.env.VITE_MOCK_ROLE) === "server" ? "server" : "local";
const isServer = mockRole === "server";
let signedIn = !isServer || params.get("session") === "1";
const mockIdentity: "access" | "passkey" = params.get("identity") === "passkey" ? "passkey" : "access";
/** `&expire=<ms>`: the session ends that long after load, so the next /api call is a 401. */
const expireMs = Number(params.get("expire") ?? 0);
const loadedAt = Date.now();

const MIN = 60_000;
const HOUR = 60 * MIN;
const DAY = 24 * HOUR;
const now = () => Date.now();
const iso = (msAgo: number) => new Date(now() - msAgo).toISOString();

/* ---------- deterministic noise ---------- */

let seed = 42;
function rand(): number {
  seed = (seed * 1664525 + 1013904223) % 4294967296;
  return seed / 4294967296;
}

/* ---------- projects ---------- */

interface MockProject {
  id: string;
  name: string;
  profile: Profile;
  stack: string[];
  path: string;
  status: ProjectStatus;
  tool: Tool | null;
  lastMs: number | null; // ms ago
  currentId: string | null;
  progress: number;
  note: string | null;
  excerpt: string;
  suggestions: string[];
}

const projects: MockProject[] = [
  {
    id: "baton",
    name: "baton",
    profile: "private",
    stack: ["Go", "React"],
    path: "~/code/private/baton",
    status: "working",
    tool: "claude",
    lastMs: 2 * MIN,
    currentId: "T-4",
    progress: 0.65,
    note: "02_Projects/Baton/Baton.md",
    excerpt: "Stage 1 in build: backlog, gates, cost ingest done; HTTP API and web UI in progress.",
    suggestions: [],
  },
  {
    id: "acme-api",
    name: "acme-api",
    profile: "work",
    stack: ["Python", "FastAPI", "React"],
    path: "~/code/work/acme-api",
    status: "working",
    tool: "codex",
    lastMs: 6 * MIN,
    currentId: "T-12",
    progress: 0.4,
    note: "02_Projects/AcmeApi/AcmeApi.md",
    excerpt: "Offboarding flow live for HQ; MDM wipe confirmation step under review.",
    suggestions: [],
  },
  {
    id: "billing-service",
    name: "billing-service",
    profile: "work",
    stack: ["C#", "Blazor", "SQL Server"],
    path: "~/code/work/billing-service",
    status: "review",
    tool: "claude",
    lastMs: 48 * MIN,
    currentId: "T-9",
    progress: 0.9,
    note: "02_Projects/BillingService/BillingService.md",
    excerpt: "Patch panel import works; nightly backup blocked on DBA grant.",
    suggestions: [],
  },
  {
    id: "log-viewer",
    name: "log-viewer",
    profile: "work",
    stack: ["Python", "Flask"],
    path: "~/code/work/log-viewer",
    status: "review",
    tool: "codex",
    lastMs: 3 * HOUR,
    currentId: "T-6",
    progress: 0.75,
    note: null,
    excerpt: "",
    suggestions: ["02_Projects/LogViewer/Log viewer.md", "06_Knowledge/Syslog.md"],
  },
  {
    id: "website",
    name: "website",
    profile: "private",
    stack: ["TypeScript", "Next.js", "Supabase"],
    path: "~/code/private/website",
    status: "working",
    tool: "claude",
    lastMs: 9 * MIN,
    currentId: "T-21",
    progress: 0.3,
    note: "02_Projects/Website/Website.md",
    excerpt: "Scoring v2 shipped to staging; no deploys at :00 and :30.",
    suggestions: [],
  },
  {
    id: "pipeline-bot",
    name: "pipeline-bot",
    profile: "private",
    stack: ["Python", "MT5"],
    path: "~/code/private/pipeline-bot",
    status: "idle",
    tool: "claude",
    lastMs: 26 * HOUR,
    currentId: "T-8",
    progress: 0.55,
    note: "02_Projects/DataPipeline/DataPipeline.md",
    excerpt: "Paper trading only, live locked. Breakout strategy backtest 2024-2026 running.",
    suggestions: [],
  },
  {
    id: "knowledge-base",
    name: "knowledge-base",
    profile: "private",
    stack: ["Python", "MCP"],
    path: "~/code/private/knowledge-base",
    status: "working",
    tool: "claude",
    lastMs: 3 * MIN,
    currentId: "T-16",
    progress: 0.35,
    note: "02_Projects/KnowledgeBase/KnowledgeBase.md",
    excerpt: "Weekly gardener stable; digest extraction moved to local model.",
    suggestions: [],
  },
  {
    id: "mobile-app",
    name: "mobile-app",
    profile: "work",
    stack: ["Go", "PRTG"],
    path: "~/code/work/mobile-app",
    status: "idle",
    tool: null,
    lastMs: 12 * DAY,
    currentId: null,
    progress: 0,
    note: null,
    excerpt: "",
    suggestions: ["02_Projects/MobileApp/Mobile app.md"],
  },
  {
    id: "infra",
    name: "infra-bot",
    profile: "private",
    stack: ["Python"],
    path: "~/code/private/infra",
    status: "idle",
    tool: null,
    lastMs: 19 * DAY,
    currentId: null,
    progress: 0,
    note: "02_Projects/Infra/Infra.md",
    excerpt: "Paused: options data feed too expensive for the strategy size.",
    suggestions: [],
  },
];

const projectName = (id: string) => projects.find((p) => p.id === id)?.name ?? id;

/* ---------- backlog ---------- */

const D1_DIFF = `--- a/~/code/work/AGENTS.md
+++ b/~/code/work/AGENTS.md
@@ -1,24 +1,14 @@
 # Working rules for ~/code/work
-
-## 1. Go style
-- gofmt, go vet, golangci-lint on every change.
-- Table tests for every package; t.Parallel where safe.
-## 2. Go project layout
-- cmd/<name>/main.go only wires; logic in internal/.
-## 15. Python
-- uv for envs, ruff + mypy --strict, pytest.
-## 16. Work specifics
-- Trust the internal CA root, auth via Entra ID, monitor via PRTG.
-- Two-step confirm for any production write.
+
+Core rules (always): small diffs, tests first, verify before done,
+never disable TLS checks, secrets never in git.
+
+Load on demand:
+- skill standards-core for review, testing, logging, errors
+- skill standards-work for the internal CA, SSO, PRTG, signing
+- skill standards-go / standards-python by language

 ## Backlog
 Every repo keeps BACKLOG.md; use the backlog skill.
-Read the full checklist before each commit (~4,100 words).
+Run \`baton check --staged\` before each commit.`;

const D2_DIFF = `--- /dev/null
+++ b/~/code/private/AGENTS.md
@@ -0,0 +1,9 @@
+# Working rules for ~/code/private
+
+Core rules (always): small diffs, tests first, verify before done.
+Load skill standards-workspace: git identity per repo,
+deploy windows (website: never at :00 or :30),
+Paper trading only, live locked.
+Merges need the owner's explicit OK. Never push.
+
+Use the backlog skill for BACKLOG.md.`;

function item(
  project_id: string,
  id: string,
  title: string,
  status: ItemStatus,
  opts: Partial<Pick<BacklogItem, "priority" | "tags" | "owner" | "size" | "notes" | "body" | "depends_on">> = {},
): BacklogItem {
  return {
    project_id,
    project: projectName(project_id),
    id,
    kind: id.startsWith("D-") ? "decision" : "task",
    title,
    status,
    priority: opts.priority ?? null,
    tags: opts.tags ?? [],
    owner: opts.owner ?? null,
    size: opts.size ?? null,
    notes: opts.notes ?? [],
    body: opts.body ?? [],
    comments: [],
    depends_on: opts.depends_on ?? [],
    waiting_for: [],
    waiting_cycle: false,
  };
}

const decisionMeta = new Map<string, { ageDays: number; diff?: string }>();
const key = (p: string, id: string) => `${p}/${id}`;

function decision(
  project_id: string,
  id: string,
  title: string,
  priority: Priority,
  ageDays: number,
  context: string,
  options: string[],
  recommendation: string,
  diff?: string,
): BacklogItem {
  decisionMeta.set(key(project_id, id), diff === undefined ? { ageDays } : { ageDays, diff });
  return item(project_id, id, title, "needs_decision", {
    priority,
    tags: ["decision"],
    notes: [
      { key: "Context", text: context },
      { key: "Options", text: options.join("; ") },
      { key: "Recommendation", text: recommendation },
    ],
  });
}

const backlog: BacklogItem[] = [
  decision(
    "billing-service",
    "D-3",
    "Nightly backup: SQL Agent job or cron on the app host?",
    "p2",
    6,
    "Backups run by hand today. DBA grant for db_backupoperator is still pending.",
    ["(a) SQL Agent job owned by DBA team", "(b) cron on the app host with a scoped login"],
    "(a), backups stay with the database team and survive app host rebuilds.",
  ),
  decision(
    "log-viewer",
    "D-4",
    "Keep SQLite for the log index or move to Postgres?",
    "p3",
    4,
    "Index is 2.1 GB after 90 days; search p95 is 1.8 s.",
    ["(a) Keep SQLite, add FTS5 and a 60-day retention", "(b) Move to the shared Postgres"],
    "(a), one less service to run; revisit at 5 GB.",
  ),
  decision(
    "pipeline-bot",
    "D-5",
    "Raise demo risk per trade from 0.5% to 1%?",
    "p2",
    3,
    "30 demo days done, max drawdown 2.4%. Live stays locked either way.",
    ["(a) Raise to 1% on demo", "(b) Keep 0.5% for 30 more days"],
    "(b), the sample is still small for the breakout set.",
  ),
  decision(
    "baton",
    "D-1",
    "Shrink ~/code/work/AGENTS.md to core + skills",
    "p1",
    0,
    "AGENTS.md is ~4,100 words and loads into every session in both tools. Most of it is language or work detail needed in a few sessions.",
    ["(a) Apply the shrink", "(b) Keep the current file"],
    "(a), about 3,400 fewer tokens per session; the rules move into on-demand skills.",
    D1_DIFF,
  ),
  decision(
    "baton",
    "D-2",
    "Add ~/code/private/AGENTS.md",
    "p2",
    0,
    "Private repos have no always-loaded rules; deploy windows live only in the brain.",
    ["(a) Add the file", "(b) Not now"],
    "(a), puts the deploy-window and paper-trading guards where agents see them.",
    D2_DIFF,
  ),
  decision(
    "baton",
    "D-3",
    "Main-session default model: keep Opus or switch?",
    "p2",
    0,
    "Opus is 71% of this week's cost. Two weeks of data are needed for a fair call.",
    ["(a) Keep Opus", "(b) Sonnet by default, Opus on request", "(c) Decide on 2027-01-01"],
    "(c), revisit with two weeks of cost data.",
  ),
  item("baton", "T-4", "HTTP API and SSE", "in_progress", { priority: "p1", tags: ["api"], owner: "agent", size: "m" }),
  item("baton", "T-5", "Web UI: crew-style dashboard", "in_progress", { priority: "p1", tags: ["ui"], owner: "agent", size: "l" }),
  item("baton", "T-6", "Personal git email for the baton repo", "blocked", {
    priority: "p3",
    tags: ["git"],
    owner: "owner",
    notes: [{ key: "Blocked", text: "personal Gmail not known yet" }],
  }),
  item("baton", "T-7", "Install launchd agent for baton serve", "in_progress", {
    priority: "p2",
    tags: ["ops"],
    owner: "agent",
    size: "s",
    notes: [
      { key: "Branch", text: "baton/T-7-install-launchd-agent" },
      { key: "Run", text: "r-0107" },
    ],
  }),
  item("baton", "T-8", "README with install and uninstall steps", "ready", { priority: "p3", tags: ["docs"], owner: "agent", size: "s" }),
  item("baton", "T-30", "Try the dark theme on the phone", "ready", { priority: "p3", tags: ["held"], owner: "agent", size: "s" }),
  item("baton", "T-20", "Chicken first", "ready", { priority: "p3", tags: ["ops"], owner: "agent", size: "s", body: ["After T-21."], depends_on: ["T-21"] }),
  item("baton", "T-21", "Egg first", "ready", { priority: "p3", tags: ["ops"], owner: "agent", size: "s", body: ["After T-20."], depends_on: ["T-20"] }),
  item("baton", "T-9", "Smoke test for the launchd install", "ready", {
    priority: "p3",
    tags: ["ops"],
    owner: "agent",
    size: "s",
    body: ["After T-7."],
    depends_on: ["T-7"],
  }),
  item("baton", "T-3", "Usage ingest for Codex .jsonl.zst", "done", {
    priority: "p2",
    notes: [{ key: "Evidence", text: "go test ./internal/usage green, commit 4be19a2" }],
  }),
  item("acme-api", "T-12", "Add uv.lock to backend", "in_progress", { priority: "p2", tags: ["deps"], owner: "agent", size: "s" }),
  item("acme-api", "T-13", "MDM wipe: two-step confirm for prod", "in_review", {
    priority: "p1",
    tags: ["security"],
    owner: "agent",
    size: "m",
    notes: [
      { key: "Branch", text: "baton/T-13-mdm-wipe-two-step-confirm" },
      { key: "Evidence", text: "gates passed, $4.12, 3 files (r-0101)" },
    ],
  }),
  item("acme-api", "T-14", "SSO group check before removal", "ready", { priority: "p2", tags: ["auth"], owner: "owner", size: "m" }),
  item("acme-api", "T-10", "Sync job logs to PRTG sensor", "done", { priority: "p3", tags: ["ops"] }),
  item("billing-service", "T-9", "Patch panel CSV import", "in_review", {
    priority: "p2",
    tags: ["feature"],
    owner: "agent",
    size: "m",
    notes: [
      { key: "Branch", text: "baton/T-9-patch-panel-csv-import" },
      { key: "Evidence", text: "gates passed, $2.41, 3 files (r-0104)" },
    ],
  }),
  item("billing-service", "T-12", "Export rack report as PDF", "ready", { priority: "p2", tags: ["feature"], owner: "agent", size: "m" }),
  item("billing-service", "T-7", "Nightly database backup", "blocked", {
    priority: "p2",
    tags: ["ops"],
    notes: [{ key: "Blocked", text: "needs db_backupoperator grant (DBA)" }],
  }),
  item("billing-service", "T-11", "Add golangci-lint config", "done", { priority: "p3", tags: ["quality"] }),
  item("billing-service", "T-14", "Rack label templates", "blocked", {
    priority: "p2",
    tags: ["feature"],
    owner: "agent",
    size: "s",
    notes: [
      { key: "Branch", text: "baton/T-14-rack-label-templates" },
      {
        key: "Blocked",
        text: "no commit on branch. Agent: I could not find where label sizes are configured; is it the LabelSize table or labels.json? (after one automatic retry)",
      },
    ],
  }),
  item("log-viewer", "T-6", "Search by device and user", "in_review", {
    priority: "p2",
    tags: ["feature"],
    owner: "agent",
    size: "m",
    notes: [
      { key: "Branch", text: "baton/T-6-search-by-device-and-user" },
      { key: "Evidence", text: "gates passed, $0.00, 2 files (r-0105)" },
    ],
  }),
  item("log-viewer", "T-8", "Pin LDAPS CA certificate", "ready", { priority: "p1", tags: ["security"], owner: "agent", size: "s" }),
  item("website", "T-21", "Lead scoring v2 on staging", "in_progress", { priority: "p1", tags: ["feature"], owner: "agent", size: "l" }),
  item("website", "T-22", "Supabase RLS for leads table", "ready", { priority: "p1", tags: ["security"], owner: "agent", size: "s" }),
  item("website", "T-19", "Email templates in Czech", "done", { priority: "p3", tags: ["copy"] }),
  item("website", "T-23", "CSV export of scored leads", "ready", { priority: "p2", tags: ["feature", "codex"], owner: "agent", size: "m" }),
  item("pipeline-bot", "T-8", "Breakout backtest 2024-2026", "in_progress", { priority: "p2", tags: ["research"], owner: "agent", size: "m" }),
  item("pipeline-bot", "T-9", "Daily drawdown guard alert", "ready", { priority: "p1", tags: ["risk"], owner: "agent", size: "s" }),
  item("knowledge-base", "T-15", "Digest dedupe across topics", "in_progress", { priority: "p3", tags: ["brain"], owner: "agent", size: "m" }),
  item("knowledge-base", "T-16", "brain_search: archive scope paging", "in_progress", {
    priority: "p2",
    tags: ["mcp"],
    owner: "agent",
    size: "s",
    notes: [
      { key: "Branch", text: "baton/T-16-brain-search-archive-scope-paging" },
      { key: "Run", text: "r-0108" },
    ],
  }),
  item("knowledge-base", "T-12", "iCloud conflict copy detector", "done", { priority: "p2", tags: ["brain"] }),
  item("mobile-app", "T-4", "PRTG sensor for printer ribbon level", "ready", { priority: "p3", tags: ["ops"], size: "s" }),
  item("infra", "T-2", "Decide on options data feed", "blocked", {
    priority: "p3",
    notes: [{ key: "Blocked", text: "waiting for vendor quote" }],
  }),
];

/* ---------- needs you: proposals, new projects ---------- */

let proposals: AuditProposal[] = [
  {
    id: "A-31",
    project_id: "acme-api",
    project: "acme-api",
    title: "No tests for backend/app/sync.py",
    check: "no-tests",
    severity: "medium",
    detail: "312 lines, 0 covering tests. Suggested: T item, owner agent, size m.",
    created: iso(2 * DAY),
  },
  {
    id: "A-32",
    project_id: "infra",
    project: "infra-bot",
    title: "Git identity is the work address in a private repo",
    check: "git-identity",
    severity: "high",
    detail: "user.email = you@work.example.com in .git/config. Expected personal address.",
    created: iso(1 * DAY),
  },
];

let newProjects: NewProject[] = [
  {
    id: "internal-tools",
    name: "internal-tools",
    path: "~/code/private/experiments/internal-tools",
    profile: "private",
    stack: ["Python"],
    has_git: false,
    discovered: iso(3 * HOUR),
  },
  {
    id: "chat-bot",
    name: "chat-bot",
    path: "~/code/work/chat-bot",
    profile: "work",
    stack: ["Go"],
    has_git: true,
    discovered: iso(1 * DAY),
  },
];

let ignoredProjects: NewProject[] = [
  { id: "old-scripts", name: "old-scripts", path: "~/code/private/old-scripts", profile: "private", stack: [], has_git: true, discovered: iso(40 * DAY) },
];

function notInBaton(): NonNullable<ProjectListResponse["not_in_baton"]> {
  const row = (state: "untracked" | "ignored") => (p: NewProject) => ({
    id: p.id,
    name: p.name,
    workspace: p.profile === "private" ? ("private" as const) : ("work" as const),
    state,
  });
  // the server role never names a work project here
  return [...newProjects.map(row("untracked")), ...ignoredProjects.map(row("ignored"))]
    .filter((r) => !isServer || r.workspace !== "work")
    .sort((a, b) => a.name.localeCompare(b.name));
}

/* ---------- gates ---------- */

const policies = new Map<string, GatePolicy[]>();
function policyFor(id: string): GatePolicy[] {
  let p = policies.get(id);
  if (!p) {
    p = [
      { check: "gitleaks", blocking: true, locked: true },
      { check: "tls-disable", blocking: true, locked: true },
      { check: "lint", blocking: false, locked: false },
      { check: "unit-tests", blocking: false, locked: false },
      { check: "typecheck", blocking: false, locked: false },
      { check: "deps-audit", blocking: false, locked: false },
    ];
    policies.set(id, p);
  }
  return p;
}

function gateRuns(id: string): GateRun[] {
  const fail = id === "log-viewer" || id === "billing-service";
  return Array.from({ length: 6 }, (_, i) => ({
    ts: iso((i * 7 + 1) * HOUR),
    result: i === 0 && fail ? "fail" : i === 3 ? "warn" : "pass",
    duration_ms: 8000 + i * 1700,
    failed: i === 0 && fail ? ["unit-tests"] : i === 3 ? ["deps-audit"] : [],
  }));
}

/* ---------- activity ---------- */

let nextEventId = 100;
const activity: ActivityEvent[] = [];
function pushEvent(kind: ActivityKind, project_id: string, text: string, msAgo = 0): ActivityEvent {
  const ev: ActivityEvent = { id: nextEventId++, ts: iso(msAgo), kind, project_id, project: projectName(project_id), text };
  activity.unshift(ev);
  activity.sort((a, b) => b.ts.localeCompare(a.ts));
  if (activity.length > 200) activity.length = 200;
  return ev;
}

pushEvent("session_start", "baton", "Session started · Claude Opus", 2 * MIN);
pushEvent("gate_pass", "acme-api", "Gate passed · 6 checks in 11 s", 6 * MIN);
pushEvent("session_start", "website", "Session started · Claude Sonnet", 9 * MIN);
pushEvent("item_moved", "acme-api", "T-13 moved to In review", 21 * MIN);
pushEvent("gate_fail", "billing-service", "Gate failed · unit-tests", 48 * MIN);
pushEvent("session_end", "knowledge-base", "Session ended · Codex gpt-5.6-luna · $0.84", 5 * HOUR);
pushEvent("decision_proposed", "baton", "D-3 proposed by retro", 6 * HOUR);
pushEvent("gate_fail", "log-viewer", "Gate failed · unit-tests", 3 * HOUR);
pushEvent("brain", "website", "Status section updated in Website", 7 * HOUR);

/* ---------- cost ---------- */

interface ProjectCost {
  id: string;
  fam: Record<string, number>;
  sessions: number;
}
const weekCost: ProjectCost[] = [
  { id: "baton", fam: { opus: 41.2, sonnet: 9.4, haiku: 1.1 }, sessions: 14 },
  { id: "website", fam: { opus: 18.6, sonnet: 7.9, haiku: 0.6 }, sessions: 9 },
  { id: "acme-api", fam: { gpt: 12.8, sonnet: 3.1, haiku: 0.4 }, sessions: 7 },
  { id: "billing-service", fam: { opus: 6.3, sonnet: 4.2 }, sessions: 5 },
  { id: "knowledge-base", fam: { gpt: 5.9, haiku: 0.3 }, sessions: 4 },
  { id: "log-viewer", fam: { gpt: 3.6, sonnet: 1.2 }, sessions: 3 },
  { id: "pipeline-bot", fam: { opus: 2.7, sonnet: 0.8 }, sessions: 2 },
  { id: "(unassigned)", fam: { sonnet: 1.4 }, sessions: 2 },
];

function sinceFactor(since: string): number {
  const m = /^(\d+)d$/.exec(since);
  const days = m?.[1] ? Number(m[1]) : 7;
  return days / 7;
}

function tokensFor(usd: number) {
  return {
    input: Math.round(usd * 21_000),
    output: Math.round(usd * 9_500),
    cache_write: Math.round(usd * 64_000),
    cache_read: Math.round(usd * 410_000),
  };
}

function costReport(since: string, by: CostBy): CostReport {
  const f = sinceFactor(since);
  let rows: CostRow[];
  if (by === "project") {
    rows = weekCost.map((p) => {
      const families = Object.entries(p.fam).map(([family, usd]) => ({ family, usd: round2(usd * f) }));
      const usd = round2(families.reduce((s, x) => s + x.usd, 0));
      return {
        key: p.id === "(unassigned)" ? p.id : projectName(p.id),
        ...tokensFor(usd),
        usd,
        unpriced: p.id === "knowledge-base" ? 3 : 0,
        sessions: Math.round(p.sessions * f),
        families,
      };
    });
  } else {
    const acc = new Map<string, { usd: number; sessions: number }>();
    for (const p of weekCost) {
      for (const [fam, usd] of Object.entries(p.fam)) {
        const k =
          by === "tool"
            ? fam === "gpt"
              ? "codex"
              : "claude"
            : fam === "gpt"
              ? "gpt-5.6-luna"
              : fam === "opus"
                ? "claude-opus-5-5"
                : fam === "sonnet"
                  ? "claude-sonnet-5-5"
                  : "claude-haiku-5-5";
        const cur = acc.get(k) ?? { usd: 0, sessions: 0 };
        cur.usd += usd * f;
        cur.sessions += Math.round((p.sessions * f) / 2);
        acc.set(k, cur);
      }
    }
    rows = [...acc.entries()].map(([k, v]) => ({
      key: k,
      ...tokensFor(v.usd),
      usd: round2(v.usd),
      unpriced: k === "gpt-5.6-luna" || k === "codex" ? 3 : 0,
      sessions: v.sessions,
    }));
  }
  rows.sort((a, b) => b.usd - a.usd);
  return { since, by, total_usd: round2(rows.reduce((s, r) => s + r.usd, 0)), rows };
}

function round2(n: number) {
  return Math.round(n * 100) / 100;
}

const topSessions: TopSession[] = [
  {
    id: "c-7f3a",
    project_id: "baton",
    project: "baton",
    tool: "claude",
    model: "claude-opus-5-5",
    started: iso(1 * DAY + 3 * HOUR),
    duration_min: 142,
    usd: 11.84,
    input: 182_000,
    output: 96_000,
    cache_read: 6_900_000,
    cache_write: 610_000,
    avg_context: 118_000,
    max_context: 191_000,
    causes: ["context reread 38x", "Opus for test fixes"],
  },
  {
    id: "c-91be",
    project_id: "website",
    project: "website",
    tool: "claude",
    model: "claude-opus-5-5",
    started: iso(2 * DAY),
    duration_min: 96,
    usd: 7.32,
    input: 140_000,
    output: 51_000,
    cache_read: 4_100_000,
    cache_write: 380_000,
    avg_context: 94_000,
    max_context: 162_000,
    causes: ["large file dumps into context", "no subagent for search"],
  },
  {
    id: "x-2d10",
    project_id: "acme-api",
    project: "acme-api",
    tool: "codex",
    model: "gpt-5.6-luna",
    started: iso(3 * DAY),
    duration_min: 71,
    usd: 4.9,
    input: 210_000,
    output: 44_000,
    cache_read: 1_900_000,
    cache_write: 0,
    avg_context: 61_000,
    max_context: 104_000,
    causes: ["repeated failing test loop (9 runs)"],
  },
  {
    id: "c-55aa",
    project_id: "baton",
    project: "baton",
    tool: "claude",
    model: "claude-sonnet-5-5",
    started: iso(3 * DAY + 5 * HOUR),
    duration_min: 58,
    usd: 3.41,
    input: 96_000,
    output: 38_000,
    cache_read: 2_200_000,
    cache_write: 190_000,
    avg_context: 72_000,
    max_context: 118_000,
    causes: ["AGENTS.md loaded 4x after compaction"],
  },
  {
    id: "c-0c4e",
    project_id: "billing-service",
    project: "billing-service",
    tool: "claude",
    model: "claude-opus-5-5",
    started: iso(4 * DAY),
    duration_min: 44,
    usd: 2.95,
    input: 64_000,
    output: 22_000,
    cache_read: 1_500_000,
    cache_write: 140_000,
    avg_context: 58_000,
    max_context: 87_000,
    causes: ["Opus for a small edit"],
  },
];

/* ---------- timeline ---------- */

function buildTimeline(days: number): TimelineDay[] {
  seed = 7;
  const titles: [string, string, "task" | "decision", string][] = [
    ["baton", "T-1", "task", "Scaffold, config, state"],
    ["baton", "T-2", "task", "Backlog parse and serialize"],
    ["acme-api", "T-10", "task", "Sync job logs to PRTG sensor"],
    ["website", "T-19", "task", "Email templates in Czech"],
    ["knowledge-base", "T-12", "task", "iCloud conflict copy detector"],
    ["billing-service", "T-11", "task", "Add golangci-lint config"],
    ["log-viewer", "D-2", "decision", "Rewrite in Go? Decision: no, keep Python"],
    ["pipeline-bot", "T-7", "task", "Spread filter for news minutes"],
    ["baton", "T-3", "task", "Usage ingest for Codex .jsonl.zst"],
    ["website", "D-9", "decision", "Supabase region: keep eu-central-1"],
  ];
  const out: TimelineDay[] = [];
  for (let i = days - 1; i >= 0; i--) {
    const d = new Date(now() - i * DAY);
    const date = d.toISOString().slice(0, 10);
    const weekend = d.getUTCDay() === 0 || d.getUTCDay() === 6;
    const done = weekend ? Math.floor(rand() * 2) : 1 + Math.floor(rand() * 5);
    const decisions = rand() > 0.7 ? 1 + Math.floor(rand() * 2) : 0;
    const usd = round2((weekend ? 2 : 6) + rand() * (weekend ? 6 : 18));
    const items = Array.from({ length: Math.min(done + decisions, 4) }, (_, k) => {
      const t = titles[(i * 3 + k) % titles.length]!;
      return { project_id: t[0], project: projectName(t[0]), id: t[1], kind: t[2], title: t[3] };
    });
    const day: TimelineDay = { date, done, decisions, usd, items };
    if (isServer && i < 3) {
      day.runs = [
        { project_id: "baton", project: "baton", item_id: `T-${7 - i}`, tool: "claude", state: i === 0 ? "running" : "merged", usd: 1.2 + i, where: "VM" },
        { project_id: MAC_PID, project: "order-tracker", item_id: "T-2", tool: "claude", state: "review", usd: 1.5, where: "Mac" },
      ];
    }
    out.push(day);
  }
  return out;
}

/* ---------- derived views ---------- */

function decisionsOpen(): Decision[] {
  return [...backlog, ...macBacklog()]
    .filter((i) => i.status === "needs_decision")
    .map((i) => {
      const meta = decisionMeta.get(key(i.project_id, i.id)) ?? { ageDays: 0 };
      const note = (k: string) => i.notes.find((n) => n.key === k)?.text ?? "";
      const d: Decision = {
        project_id: i.project_id,
        project: i.project,
        id: i.id,
        title: i.title,
        priority: i.priority,
        age_days: meta.ageDays,
        context: note("Context"),
        options: note("Options")
          .split(";")
          .map((s) => s.trim())
          .filter(Boolean),
        recommendation: note("Recommendation"),
      };
      if (meta.diff !== undefined) d.diff = meta.diff;
      if (i.where) {
        d.where = i.where;
        if (i.command) d.command = i.command;
      }
      return d;
    })
    .sort((a, b) => b.age_days - a.age_days);
}

/** Server role: private projects that were moved to the VM; the rest stay on the Mac. */
const SERVER_HOMED: Record<string, SyncStatus> = {
  baton: { ahead: 0, behind: 0, paused: false, reason: "", at: new Date(Date.now() - 4 * MIN).toISOString() },
  "knowledge-base": { ahead: 2, behind: 0, paused: false, reason: "", at: new Date(Date.now() - 11 * MIN).toISOString() },
  website: {
    ahead: 0,
    behind: 1,
    paused: true,
    reason: "main moved on the Mac during a merge",
    at: new Date(Date.now() - 3 * HOUR).toISOString(),
  },
};

/** Server role: server-homed projects whose agents wait for "Allow agents" (a fresh move starts held). */
const dispatchHeld = new Set<string>(["knowledge-base", "x-timetable", "x-village", "x-kit"]);

/** A project the server runs agents for: homed on it from the start, listed by the Projects view only, or moved. */
const hasServerHome = (id: string): boolean =>
  id in SERVER_HOMED || ["x-timetable", "x-village", "x-kit"].includes(id) || movedHome.has(id) || adoptedIds.has(id);

/** T-49: projects "Adopt from Forgejo" added in this mock session (held, like every fresh move). */
const adoptedIds = new Set<string>();

/** T-49: the repos of the mock Forgejo and what adopting each would do (owner/name, lower case). */
interface MockRepo {
  key: string;
  base: string;
  backlog: "present" | "create" | "local";
  protected: boolean;
  bot_can_push: boolean;
  /** the Forgejo repo cannot be adopted for this reason */
  refusal?: string;
}
const MOCK_REPOS: MockRepo[] = [
  { key: "acme/shop", base: "server-production-state", backlog: "create", protected: true, bot_can_push: true },
  { key: "labs/website", base: "dev", backlog: "present", protected: true, bot_can_push: true },
  { key: "acme/locked-line", base: "release", backlog: "local", protected: true, bot_can_push: false },
  { key: "baton/baton", base: "main", backlog: "present", protected: true, bot_can_push: true, refusal: "baton/baton is already homed on this server (or a home move of it from the Mac is pending); nothing to adopt" },
  { key: "acme/half-moved", base: "main", backlog: "present", protected: true, bot_can_push: true },
  { key: "labs/old-move", base: "dev", backlog: "present", protected: true, bot_can_push: true },
  { key: "labs/read-only", base: "dev", backlog: "present", protected: false, bot_can_push: false, refusal: "forgejo: the Baton bot has no push permission on labs/read-only; add it to a team with Write" },
];

/** T-49: home moves a Mac started and did not finish; a fresh one blocks adopting the same repo. */
const pendingMoves: { key: string; device: string; local_id: string; base_branch: string; created: string; stale: boolean; cloning: boolean }[] = [
  { key: "acme/half-moved", device: "mac", local_id: "x-half", base_branch: "main", created: new Date(Date.now() - 10 * 60_000).toISOString(), stale: false, cloning: false },
  { key: "labs/old-move", device: "mac", local_id: "x-old", base_branch: "dev", created: new Date(Date.now() - 5 * 3_600_000).toISOString(), stale: true, cloning: false },
  { key: "acme/cloning-now", device: "mac", local_id: "x-clone", base_branch: "main", created: new Date(Date.now() - 60_000).toISOString(), stale: false, cloning: true },
];
const NEED_PASSKEY_ADOPT = "adopting a repo needs a session signed in with a passkey: sign out and sign in again with your passkey";

function adoptReport(repo: string): Record<string, unknown> {
  const empty = { key: "", owner: "", name: "", base_branch: "", dir: "", backlog: "", protected: false, bot_can_push: false, steps: [], warnings: [], digest: "", applied: false };
  const k = repo.trim().toLowerCase();
  const [owner = "", name = ""] = k.split("/");
  if (!owner || !name || k.split("/").length !== 2) return { ...empty, refusals: [`"${repo.trim().slice(0, 80)}" is not <owner>/<repo name>`] };
  if (k.includes("work")) return { ...empty, key: k, owner, name, refusals: [`${k} mentions Work: Work projects stay on the Mac and never go to the server`] };
  if (!["acme", "labs", "baton"].includes(owner))
    return { ...empty, refusals: [`owner "${owner}" is not server.forgejo_owner or in server.forgejo_adopt_owners; add the organisation to forgejo_adopt_owners in the server's config.toml (and give the Baton bot Write on the repo) first`] };
  const r = MOCK_REPOS.find((x) => x.key === k);
  if (!r) return { ...empty, key: k, owner, name, refusals: [`${k} does not exist in Forgejo, or the Baton bot cannot see it; Baton adopts existing repos only and never creates one here`] };
  const pend = pendingMoves.find((m) => m.key === r.key);
  if (pend && !pend.stale)
    return { ...empty, key: r.key, owner, name, refusals: [`a home move of ${r.key} from the Mac (device ${pend.device}) is pending, started 10m0s ago; it expires after 1h0m0s, or cancel it with \`baton home cancel ${pend.key}\` (or the Cancel button under Projects)`] };
  const done = [...adoptedIds].some((id) => EXTRA_PROJECTS.find((e) => e.id === id)?.name === name);
  if (r.refusal || done)
    return { ...empty, key: r.key, owner, name, refusals: [done ? `${r.key} is already homed on this server (or a home move of it from the Mac is pending); nothing to adopt` : (r.refusal ?? "")] };
  const dir = `/srv/baton/repos/${owner}@${name}`;
  const steps = [
    `clone ${r.key} over SSH on branch ${r.base} (its default branch) into ${dir}`,
    `register the project with its agents held; every run branch, Merge and bookkeeping commit uses ${r.base}`,
    r.backlog === "present"
      ? `BACKLOG.md is on ${r.base}: nothing to create`
      : r.backlog === "create"
        ? `BACKLOG.md is missing: create it as the first Baton bookkeeping commit on ${r.base} and push it (fast-forward, never forced)`
        : `BACKLOG.md is missing and the bot may not push to ${r.base}: NOTHING is pushed; the backlog starts local (first backlog write creates the file)`,
  ];
  if (pend) steps.unshift(`replace the stale home move of ${r.key} that device ${pend.device} announced 5h0m0s ago and never finished (cancel one yourself with \`baton home cancel\`)`);
  const warnings =
    r.backlog === "local"
      ? [`The Baton bot cannot push to ${r.base} (a protection rule keeps it out). Baton's bookkeeping commits (backlog changes) and Merges into ${r.base} stay local on the VM; the sync shows "the bot cannot push to ${r.base}" for this project until you add the bot to the rule's push list, or merge a BACKLOG.md into ${r.base} yourself. Agent branches (baton/*) push fine, and because they are cut from the local ${r.base} they carry that local BACKLOG.md commit, so merging one in Forgejo brings the file in.`]
      : [];
  return { key: r.key, owner, name, base_branch: r.base, dir, backlog: r.backlog, protected: r.protected, bot_can_push: r.bot_can_push, steps, refusals: [], warnings, digest: `d-${r.key}-${r.base}`, applied: false };
}

/** `?nopasskey=1`: the session did not sign in with a passkey, so allowing agents and the autostart switch are refused. */
const noPasskey = typeof window !== "undefined" && new URLSearchParams(window.location.search).get("nopasskey") === "1";
const NEED_PASSKEY = "allowing agents to run on the server needs a session signed in with a passkey: sign out and sign in again with your passkey";

function homeOf(id: string): Home {
  if (!isServer) return "local";
  return id in SERVER_HOMED ? "server" : "mac";
}

let doneToday = 4;

function overview(): Overview {
  const active = projects.filter((p) => p.lastMs !== null && p.lastMs <= 7 * DAY);
  const out: Overview = {
    pulse: {
      done_week: 17 + doneToday - 4,
      done_prev: 13,
      cost_week: 128.04,
      cost_prev: 104.5,
      cost_per_done: round2(128.04 / (17 + doneToday - 4)),
      gate_pass_rate: 0.86,
    },
    center: {
      done_today: doneToday,
      live_sessions: projects.filter((p) => p.status === "working").length,
      decisions_waiting: backlog.filter((i) => i.status === "needs_decision").length,
      waiting_for_you: liveSessions().filter((x) => x.state === "waiting").length,
      approvals: liveSessions().filter((x) => x.state === "approval").length,
    },
    projects: active.map((p) => {
      const cur = p.currentId ? backlog.find((i) => i.project_id === p.id && i.id === p.currentId) : undefined;
      return {
        id: p.id,
        name: p.name,
        profile: p.profile,
        work: p.profile === "work",
        stack: p.stack,
        status: p.status,
        current: cur ? { id: cur.id, title: cur.title, progress: p.progress } : null,
        last_activity: p.lastMs === null ? null : iso(p.lastMs),
        tool: p.tool,
        home: homeOf(p.id),
        decisions: backlog.filter((i) => i.project_id === p.id && i.status === "needs_decision").length,
        agents: liveSessions()
          .filter((x) => x.project_id === p.id && x.state !== "ended")
          .map((x) => ({ tool: x.tool, state: x.state, model: x.model })),
      };
    }),
    quiet: projects.length - active.length + EXTRA_PROJECTS.length,
  };
  if (isServer) out.projects.push(...macSummaries());
  return out;
}

function knowledge(): KnowledgeProject[] {
  return projects.map((p) => ({
    id: p.id,
    name: p.name,
    profile: p.profile,
    brain_note: p.note,
    status_excerpt: p.excerpt,
    updated: p.note ? iso((p.lastMs ?? DAY) + 2 * HOUR) : null,
    suggestions: p.suggestions,
  }));
}

function nextTaskId(projectId: string): string {
  const nums = backlog
    .filter((i) => i.project_id === projectId && i.id.startsWith("T-"))
    .map((i) => Number(i.id.slice(2)));
  return `T-${Math.max(0, ...nums) + 1}`;
}

/* ---------- stage 2: agent sessions ---------- */

const LOADED = Date.now();
/** Absolute time `msAgo` before the mock loaded, so "time in state" keeps counting. */
const at = (msAgo: number) => new Date(LOADED - msAgo).toISOString();
const SEC = 1000;

interface MockSession extends Omit<AgentSession, "project" | "state_since" | "last_seen"> {
  sinceMs: number;
  seenMs: number;
}

const sessions: MockSession[] = [
  { tool: "claude", session: "c-4e1d9a20", project_id: "baton", item_id: "T-5", model: "claude-opus-5-5", state: "approval", sinceMs: 2 * MIN, seenMs: 2 * MIN, last_action: "Bash docker", origin: "owner", usd: 3.12 },
  { tool: "claude", session: "c-91be7c03", project_id: "website", item_id: "T-21", model: "claude-sonnet-5-5", state: "approval", sinceMs: 40 * SEC, seenMs: 40 * SEC, last_action: "Bash supabase", origin: "owner", usd: 1.47 },
  { tool: "claude", session: "c-0c4e55aa", project_id: "billing-service", item_id: "", model: "claude-opus-5-5", state: "waiting", sinceMs: 6 * MIN, seenMs: 6 * MIN, last_action: "Read Import.cs", origin: "owner", usd: 2.08 },
  { tool: "codex", session: "x-2d10f7e1", project_id: "acme-api", item_id: "T-12", model: "gpt-5.6-luna", state: "waiting", sinceMs: 14 * MIN, seenMs: 14 * MIN, last_action: "exec uv", origin: "owner", usd: 0 },
  { tool: "claude", session: "c-7f3a0b11", project_id: "baton", item_id: "T-7", model: "claude-sonnet-5-5", state: "working", sinceMs: 70 * SEC, seenMs: 4 * SEC, last_action: "Edit launchd.go", origin: "dispatch:r-0107", usd: 0.84 },
  { tool: "claude", session: "c-a19e4420", project_id: "knowledge-base", item_id: "T-16", model: "claude-sonnet-5-5", state: "working", sinceMs: 3 * MIN, seenMs: 9 * SEC, last_action: "Bash pytest", origin: "dispatch:r-0108", usd: 1.36 },
  { tool: "codex", session: "x-5b2c8d90", project_id: "pipeline-bot", item_id: "T-8", model: "gpt-5.6-luna", state: "working", sinceMs: 11 * MIN, seenMs: 20 * SEC, last_action: "mcp brain_read 02_Projects/DataPipeline/DataPipeline.md", origin: "owner", usd: 0 },
  { tool: "claude", session: "c-3d77e2b5", project_id: "log-viewer", item_id: "", model: "claude-sonnet-5-5", state: "idle", sinceMs: 52 * MIN, seenMs: 52 * MIN, last_action: "Read search.py", origin: "owner", usd: 0.66 },
  { tool: "claude", session: "c-be90a6f2", project_id: "mobile-app", item_id: "T-4", model: "claude-haiku-5-5", state: "ended", sinceMs: 5 * HOUR, seenMs: 5 * HOUR, last_action: "Write sensor.go", origin: "owner", usd: 0.31 },
  { tool: "codex", session: "x-81ff03c4", project_id: "knowledge-base", item_id: "T-15", model: "gpt-5.6-luna", state: "ended", sinceMs: 3 * HOUR, seenMs: 3 * HOUR, last_action: "exec pytest", origin: "owner", usd: 0 },
];

const STATE_ORDER: Record<AgentState, number> = { approval: 0, waiting: 1, working: 2, idle: 3, ended: 4 };

/** Server role: the VM runs the dispatched sessions and the private projects it hosts. */
function sourceOf(x: { origin: string; project_id: string }): AgentSession["source"] {
  if (!isServer) return undefined;
  if (x.origin.startsWith("dispatch:")) return "dispatch";
  return x.project_id in SERVER_HOMED ? "vm" : "mac";
}

function liveSessions(): AgentSession[] {
  return sessions
    .map(({ sinceMs, seenMs, ...x }) => {
      const source = sourceOf(x);
      return { ...x, source, where: source ? (source === "mac" ? "Mac" : "VM") : undefined, project: projectName(x.project_id), state_since: at(sinceMs), last_seen: at(seenMs) };
    })
    .sort((a, b) => STATE_ORDER[a.state] - STATE_ORDER[b.state] || b.state_since.localeCompare(a.state_since));
}

function waitingSessions(): WaitingSession[] {
  return liveSessions()
    .filter((x) => x.state === "approval" || x.state === "waiting")
    .map(({ tool, session, project_id, project, state, state_since, last_action }) => ({
      tool,
      session,
      project_id,
      project,
      state,
      state_since,
      last_action,
    }));
}

/* ---------- stage 2: dispatcher ---------- */

let dispatchPaused = false;
/** T-56: `&drain=1` a deploy is draining; `&breaker=1` the global breaker tripped and one project is skipped */
const mockDrain = params.get("drain") === "1";
let breakerTripped = params.get("breaker") === "1";
let breakerSkipped = params.get("breaker") === "1" || params.get("skipped") === "1";
const spentToday = 18.42;
let codexRuns = 2;
const CAP: Record<Size, number> = { s: 3, m: 8, l: 15 };
let nextRun = 109;

function mkRun(project_id: string, item_id: string, o: Partial<Run> & Pick<Run, "tool" | "model" | "size" | "branch" | "state">, startedMs: number, endedMs: number | null): Run {
  return {
    id: o.id ?? `r-0${nextRun++}`,
    project_id,
    project: projectName(project_id),
    item_id,
    tool: o.tool,
    model: o.model,
    size: o.size,
    branch: o.branch,
    base_branch: o.base_branch ?? "main",
    state: o.state,
    started: at(startedMs),
    ended: endedMs === null ? null : at(endedMs),
    usd: o.usd ?? 0,
    cap_usd: CAP[o.size],
    reason: o.reason ?? "",
    summary: o.summary ?? "",
    profile: o.profile ?? "",
    route: o.route ?? "",
  };
}

const runs: Run[] = [
  mkRun("baton", "T-7", { id: "r-0107", tool: "claude", model: "claude-sonnet-5-5", size: "s", branch: "baton/T-7-install-launchd-agent", state: "running", usd: 0.84 }, 6 * MIN, null),
  mkRun("knowledge-base", "T-16", { id: "r-0108", tool: "claude", profile: "deepseek", model: "deepseek-v4-pro", size: "s", branch: "baton/T-16-brain-search-archive-scope-paging", state: "running", usd: 1.36 }, 17 * MIN, null),
];

function queue(): QueuedItem[] {
  const busy = new Set(runs.filter((r) => r.state === "running").map((r) => r.project_id));
  return backlog
    .filter((i) => i.status === "ready" && i.owner === "agent" && !i.tags.includes("security") && !i.tags.includes("prod"))
    .filter((i) => !(i.project_id === "mobile-app"))
    .sort((a, b) => Number(busy.has(a.project_id)) - Number(busy.has(b.project_id)) || (a.priority ?? "p9").localeCompare(b.priority ?? "p9"))
    .slice(0, 5)
    .map((i) => {
      const size: Size = i.size ?? "m";
      const codex = i.tags.includes("codex");
      return {
        project_id: i.project_id,
        project: i.project,
        item_id: i.id,
        title: i.title,
        size,
        tool: codex ? "codex" : "claude",
        model: codex ? "gpt-5.6-luna" : size === "s" ? "claude-sonnet-5-5" : "claude-opus-5-5",
      };
    });
}

function dispatchStatus(): DispatchStatus {
  const wait = planWaits()[0];
  const reason = dispatchPaused ? "paused" : spentToday > limits.daily_usd - CAP.s ? "budget reached" : wait ? wait.text : "";
  const skipped = breakerSkipped
    ? [
        {
          project_id: "knowledge-base",
          project: projectName("knowledge-base"),
          until: at(-45 * MIN),
          failures: 3,
          last: "gates failed",
          text: "circuit breaker: 3 failures in a row, skipped until 14:05 (last: gates failed)",
        },
      ]
    : [];
  return {
    draining: mockDrain,
    breaker: {
      tripped: breakerTripped,
      reason: breakerTripped ? "3 infrastructure failures within 30 min; last: anthropic 529" : "",
      ...(breakerTripped ? { since: at(5 * MIN), next_probe: at(-3 * MIN) } : {}),
      skipped,
      waiting: breakerTripped ? 2 : 0,
    },
    budget_error: "",
    egress: isServer ? { enabled: true, allowed: 412, denied: 3, top_denied: ["telemetry.example.net x2", "evil.example.org x1"] } : { enabled: false },
    enabled: true,
    paused: dispatchPaused,
    reason,
    spent_usd: round2(spentToday),
    budget_usd: limits.daily_usd,
    codex_runs: codexRuns,
    codex_limit: limits.codex_runs_per_day,
    running: runs.filter((r) => r.state === "running").map((r) => ({ ...r, where: whereOwn() })),
    queue: queue(),
    month_spent_usd: monthSpent,
    month_budget_usd: limits.monthly_usd,
    reserved_usd: 4.4,
    plan_waits: planWaits(),
  };
}

function nextMonday7(): string {
  const d = new Date(LOADED);
  const add = (8 - d.getDay()) % 7 || 7;
  d.setDate(d.getDate() + add);
  d.setHours(7, 0, 0, 0);
  return d.toISOString();
}

function systemStatus(): SystemStatus {
  const ds = dispatchStatus();
  return {
    serve: { started: at(3 * HOUR + 12 * MIN), version: "0.4.0" },
    scan: { last: iso(4 * MIN) },
    ingest: { last: iso(1 * SEC), ok: true },
    hooks: { installed: true, last_event: iso(3 * SEC) },
    weekly: { next: nextMonday7(), last: at(4 * DAY), last_ok: true },
    dispatch: { enabled: ds.enabled, paused: ds.paused, reason: ds.reason, notify: true },
    // `&alert=1`: an open problem, as `baton alert` / `baton health` leave one
    ...(params.get("alert") === "1"
      ? { alerts: [{ name: "disk:/srv", message: "disk /srv is 91% full (limit 85%)", since: iso(25 * MIN) }] }
      : {}),
    owner_handle: "owner",
    vault_name: "Brain",
    work_profile: "work",
    ...(isServer
      ? {
          server: { role: "server", public_host: "baton.example.net" },
          forgejo: { last_sync: iso(4 * MIN), ok: true },
          syncthing: { state: "idle", last: iso(9 * MIN) },
          satellites: [{ name: "Mac", last_seen: iso(12 * SEC) }],
          where: "VM",
          links: {
            satellites: [{ id: "d-1", name: "Mac", online: !macOffline, last_seen: macOffline ? iso(3 * HOUR) : iso(12 * SEC) }],
            runner: { state: "on" as const, detail: `${runs.filter((r) => r.state === "running").length} runs` },
          },
        }
      : isSat
        ? {
            where: "Mac",
            links: {
              server: satUnreachable
                ? { state: "unreachable" as const, last_ok: iso(40 * MIN), last_fail: iso(20 * SEC), error: "network error: connection refused" }
                : { state: "connected" as const, last_ok: iso(20 * SEC), last_fail: null, error: "" },
            },
          }
        : {}),
  };
}

/** The server's waiting_for: the dependencies that are in the backlog and not Done (a missing one counts as done). */
function refreshWaiting(): void {
  for (const it of backlog) {
    it.waiting_for = it.depends_on.filter((d) => {
      const dep = backlog.find((i) => i.project_id === it.project_id && i.id === d);
      return dep !== undefined && dep.status !== "done";
    });
  }
  // a cycle: following unfinished dependencies leads back to the item itself
  for (const it of backlog) {
    const seen = new Set<string>();
    const walk = (cur: BacklogItem): boolean =>
      cur.depends_on.some((d) => {
        if (d === it.id) return true;
        const dep = backlog.find((i) => i.project_id === it.project_id && i.id === d);
        if (!dep || dep.status === "done" || seen.has(d)) return false;
        seen.add(d);
        return walk(dep);
      });
    it.waiting_cycle = it.waiting_for.length > 0 && walk(it);
  }
}

function runNow(projectId: string, id: string): Run {
  refreshWaiting();
  const it = backlog.find((i) => i.project_id === projectId && i.id === id);
  if (!it) throw new MockError(404, "item not found");
  if (it.status !== "ready") throw new MockError(409, `${id} is not in Ready`);
  if (it.waiting_for.length > 0)
    throw new MockError(409, `dispatch: ${projectName(projectId)} ${id} waits for ${it.waiting_for.join(", ")} (not Done): waiting for a task that is not Done`);
  if (runs.some((r) => r.project_id === projectId && r.state === "running"))
    throw new MockError(409, `${projectName(projectId)} already has a running agent (max 1 per project)`);
  const size: Size = it.size ?? "m";
  if (spentToday + CAP[size] > 50) throw new MockError(409, "daily budget reached");
  const codex = it.tags.includes("codex");
  const slug = it.title.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "").slice(0, 40);
  const run = mkRun(projectId, id, {
    tool: codex ? "codex" : "claude",
    model: codex ? "gpt-5.6-luna" : size === "s" ? "claude-sonnet-5-5" : "claude-opus-5-5",
    size,
    branch: `baton/${id}-${slug}`,
    state: "running",
  }, -(Date.now() - LOADED), null);
  if (codex) codexRuns++;
  runs.push(run);
  it.status = "in_progress";
  it.notes.push({ key: "Branch", text: run.branch }, { key: "Run", text: run.id });
  emit(pushEvent("run_started", projectId, `${id} started by ${run.tool === "codex" ? "Codex" : "Claude"} · ${run.branch}`));
  return run;
}

/* ---------- stage 2: reviews ---------- */

const T9_DIFF = `diff --git a/Import/PatchPanelCsv.cs b/Import/PatchPanelCsv.cs
new file mode 100644
--- /dev/null
+++ b/Import/PatchPanelCsv.cs
@@ -0,0 +1,18 @@
+namespace BillingService.Import;
+
+public sealed record PatchPanelRow(string Rack, string Panel, int Port, string Target);
+
+public static class PatchPanelCsv
+{
+    public static IEnumerable<PatchPanelRow> Parse(TextReader reader)
+    {
+        string? line;
+        var n = 0;
+        while ((line = reader.ReadLine()) is not null)
+        {
+            if (n++ == 0 || line.Trim().Length == 0) continue; // header, blank
+            var f = line.Split(';');
+            yield return new PatchPanelRow(f[0], f[1], int.Parse(f[2]), f[3]);
+        }
+    }
+}
diff --git a/Pages/Import.razor b/Pages/Import.razor
--- a/Pages/Import.razor
+++ b/Pages/Import.razor
@@ -12,6 +12,9 @@
 <InputFile OnChange="Upload" accept=".csv" />
-<p>Only Excel files are supported.</p>
+<p>Upload the patch panel CSV (Rack;Panel;Port;Target).</p>
+@if (rows is not null)
+{
+    <p>@rows.Count rows ready to import.</p>
+}
diff --git a/Tests/PatchPanelCsvTests.cs b/Tests/PatchPanelCsvTests.cs
--- /dev/null
+++ b/Tests/PatchPanelCsvTests.cs
@@ -0,0 +1,9 @@
+public class PatchPanelCsvTests
+{
+    [Fact]
+    public void SkipsHeaderAndBlankLines()
+    {
+        var rows = PatchPanelCsv.Parse(new StringReader("Rack;Panel;Port;Target\\n\\nR1;P2;14;SW-03\\n")).ToList();
+        Assert.Single(rows);
+    }
+}`;

const T13_DIFF = `diff --git a/backend/app/wipe.py b/backend/app/wipe.py
--- a/backend/app/wipe.py
+++ b/backend/app/wipe.py
@@ -21,9 +21,17 @@ def wipe_device(device_id: str, actor: str) -> WipeResult:
-    return mdm.device_wipe(device_id)
+    if settings.environment == "prod":
+        token = confirmations.issue(device_id, actor, ttl_s=120)
+        return WipeResult(status="needs_confirm", confirm_token=token)
+    return mdm.device_wipe(device_id)
+
+
+def confirm_wipe(device_id: str, actor: str, token: str) -> WipeResult:
+    confirmations.consume(device_id, actor, token)  # raises on mismatch or expiry
+    audit.record("wipe", device_id=device_id, actor=actor)
+    return mdm.device_wipe(device_id)`;

const T6_DIFF = `diff --git a/app/search.py b/app/search.py
--- a/app/search.py
+++ b/app/search.py
@@ -8,7 +8,12 @@ def search(q: Query) -> list[LogLine]:
-    sql = "SELECT * FROM log WHERE line MATCH ?"
-    return db.query(sql, (q.text,))
+    clauses, args = ["line MATCH ?"], [q.text]
+    if q.device:
+        clauses.append("device = ?"); args.append(q.device)
+    if q.user:
+        clauses.append("user = ?"); args.append(q.user)
+    return db.query(f"SELECT * FROM log WHERE {' AND '.join(clauses)} LIMIT 500", tuple(args))
diff --git a/templates/search.html b/templates/search.html
--- a/templates/search.html
+++ b/templates/search.html
@@ -4,3 +4,5 @@
 <input name="q" placeholder="Search logs">
+<input name="device" placeholder="Device">
+<input name="user" placeholder="User">`;

const GATES_OK = `gitleaks     pass  0.8 s
tls-disable  pass  0.1 s
lint         pass  4.2 s
unit-tests   pass  9.6 s
typecheck    pass  3.1 s`;

const reviewDetails = new Map<string, ReviewDetail>([
  [
    key("billing-service", "T-9"),
    {
      run: mkRun("billing-service", "T-9", {
        id: "r-0104",
        tool: "claude",
        model: "claude-opus-5-5",
        size: "m",
        branch: "baton/T-9-patch-panel-csv-import",
        state: "review",
        usd: 2.41,
        summary:
          "Added a CSV import for patch panels (Rack;Panel;Port;Target) next to the Excel one.\nVerified: dotnet test green (42 tests, 1 new), baton check --full passed.\nOpen risk: ports are parsed with int.Parse; a malformed file throws and the page shows the generic error.",
      }, 2 * HOUR, 80 * MIN),
      files: [
        { path: "Import/PatchPanelCsv.cs", added: 18, deleted: 0 },
        { path: "Pages/Import.razor", added: 4, deleted: 1 },
        { path: "Tests/PatchPanelCsvTests.cs", added: 9, deleted: 0 },
      ],
      diff: T9_DIFF,
      truncated: false,
      gates: GATES_OK,
    },
  ],
  [
    key("acme-api", "T-13"),
    {
      run: mkRun("acme-api", "T-13", {
        id: "r-0101",
        tool: "claude",
        model: "claude-opus-5-5",
        size: "m",
        branch: "baton/T-13-mdm-wipe-two-step-confirm",
        state: "review",
        usd: 4.12,
        summary:
          "Production wipes now return a confirm token; a second call with the token performs the wipe and writes an audit entry.\nVerified: pytest 88 passed, baton check --full passed.\nOpen risk: the confirm store is in memory, so a restart between the two steps drops pending confirmations.",
      }, 5 * HOUR, 4 * HOUR),
      files: [
        { path: "backend/app/wipe.py", added: 9, deleted: 1 },
        { path: "backend/app/confirmations.py", added: 34, deleted: 0 },
        { path: "backend/tests/test_wipe.py", added: 41, deleted: 0 },
      ],
      diff: T13_DIFF,
      truncated: false,
      gates: GATES_OK,
    },
  ],
  [
    key("log-viewer", "T-6"),
    {
      run: mkRun("log-viewer", "T-6", {
        id: "r-0105",
        tool: "codex",
        model: "gpt-5.6-luna",
        size: "m",
        branch: "baton/T-6-search-by-device-and-user",
        state: "review",
        usd: 0,
        summary:
          "Search takes optional device and user filters; results are capped at 500 lines.\nVerified: pytest 31 passed, baton check --full passed (deps-audit warned).",
      }, 3 * HOUR + 40 * MIN, 3 * HOUR),
      files: [
        { path: "app/search.py", added: 6, deleted: 2 },
        { path: "templates/search.html", added: 2, deleted: 0 },
      ],
      diff: T6_DIFF,
      truncated: false,
      gates: GATES_OK.replace("typecheck    pass  3.1 s", "typecheck    pass  3.1 s\ndeps-audit   warn  2.7 s  jinja2 3.1.3 has a moderate advisory"),
      autopilot: {
        review_id: 31,
        item_id: "T-6",
        outcome: "not_approved",
        detail: "the reviewer asked for changes",
        findings: ["The 500-line cap is applied after the filter, so a broad query still reads the whole log."],
        merged: false,
        at: new Date(Date.now() - 20 * 60_000).toISOString(),
        revertable: false,
      },
    },
  ],
]);

const reviewTitles = new Map<string, string>([
  [key("billing-service", "T-9"), "Patch panel CSV import"],
  [key("acme-api", "T-13"), "MDM wipe: two-step confirm for prod"],
  [key("log-viewer", "T-6"), "Search by device and user"],
]);

function reviewsReady(): ReviewReady[] {
  return [...reviewDetails.entries()]
    .filter(([, d]) => d.run.state === "review")
    .sort((a, b) => (a[1].run.ended ?? "").localeCompare(b[1].run.ended ?? ""))
    .map(([k, d]) => ({
      project_id: d.run.project_id,
      project: d.run.project,
      item_id: d.run.item_id,
      title: reviewTitles.get(k) ?? d.run.item_id,
      usd: d.run.usd,
      summary: d.run.summary,
      where: d.where ?? whereOwn(),
    }));
}

/* ---------- review queue (T-73) ---------- */

/** the AI review's state per run in the mock: one approved, one with changes asked, one stale */
const queueAI = new Map<string, Partial<ReviewQueueItem>>([
  [key("billing-service", "T-9"), { ai: "approved", tip: "a1b2c3d4e5f60718", findings: ["nit: the CSV column names could be constants"] }],
  [
    key("acme-api", "T-13"),
    { ai: "approved", tip: "b2c3d4e5f6071829", needs_look: ["production line main", "tagged #prod"], look_key: "look-t13", findings: ["The confirm token is bound to the device id."] },
  ],
  [
    key("log-viewer", "T-6"),
    { ai: "changes", ai_detail: "the reviewer asked for changes", findings: ["The search ignores the user filter."], conflict: true, stale: true, stale_why: "conflicts with main", age_days: 4 },
  ],
]);

function reviewQueue(): ReviewQueue {
  const items: ReviewQueueItem[] = [...reviewDetails.entries()]
    .filter(([, d]) => d.run.state === "review" && !d.where)
    .map(([k, d]) => ({
      project_id: d.run.project_id,
      project: d.run.project,
      item_id: d.run.item_id,
      title: reviewTitles.get(k) ?? d.run.item_id,
      usd: d.run.usd,
      summary: d.run.summary,
      ended: d.run.ended ?? null,
      age_days: 0,
      ai: "pending" as const,
      findings: [],
      conflict: false,
      stale: false,
      base_branch: "main",
      needs_look: [],
      ...queueAI.get(k),
    }));
  return { items, approved: items.filter((i) => i.ai === "approved").length, stale_days: 3, review_all: true };
}

const REBASE_FEEDBACK =
  "This branch is stale: its base branch moved on and the merge may conflict. Merge the base branch into this branch (git merge, never rebase or force: the history stays), resolve every conflict keeping the intent of both sides, run the project's checks, and commit. Change nothing else.";

function reviewQueueRoute(method: string, p: string[], b: Record<string, unknown>): unknown {
  if (method === "GET" && !p[2]) return reviewQueue();
  if (method === "POST" && p[2] === "merge") {
    const items = (b.items as { project_id: string; item_id: string; tip: string; confirmed_base?: string; look_key?: string }[]) ?? [];
    if (items.length === 0) throw new MockError(400, "items: 1 to 50 runs to merge");
    const results: QueueMergeResult[] = items.map((it) => {
      const ai = queueAI.get(key(it.project_id, it.item_id));
      if (!ai || ai.ai !== "approved" || ai.tip !== it.tip) {
        return { ...it, ok: false, error: "the AI review did not approve this commit (it moved or was reviewed again): look at it again" };
      }
      const look = ai.needs_look ?? [];
      if (look.length > 0 && items.length > 1) {
        return { project_id: it.project_id, item_id: it.item_id, ok: false, error: `needs your look (${look.join("; ")}): merge it on its own` };
      }
      if (look.length > 0 && (it.confirmed_base !== "main" || it.look_key !== ai.look_key)) {
        return { project_id: it.project_id, item_id: it.item_id, ok: false, error: `needs your look (${look.join("; ")}): confirm the base branch main` };
      }
      try {
        reviewAction(it.project_id, it.item_id, "merge", {});
        return { project_id: it.project_id, item_id: it.item_id, ok: true };
      } catch (e) {
        return { project_id: it.project_id, item_id: it.item_id, ok: false, error: e instanceof Error ? e.message : String(e) };
      }
    });
    return { merged: results.filter((r) => r.ok).length, results };
  }
  if (method === "POST" && p[2] === "rebase") {
    return reviewAction(String(b.project_id ?? ""), String(b.item_id ?? ""), "send-back", { feedback: REBASE_FEEDBACK });
  }
  throw new MockError(404, "not found");
}

/**
 * Mirrors the server's refusals: acme-api T-13 has a dirty main tree, log-viewer T-6
 * conflicts with main. Both answer 409 and change nothing.
 */
function reviewAction(projectId: string, id: string, action: string, b: Record<string, unknown>): unknown {
  const d = reviewDetails.get(key(projectId, id));
  const it = backlog.find((i) => i.project_id === projectId && i.id === id);
  if (!d || !it || d.run.state !== "review") throw new MockError(404, "no review for this item");
  const today = new Date().toISOString().slice(0, 10);
  if (action === "merge") {
    if (projectId === "acme-api")
      throw new MockError(409, "main working tree is not clean: backend/app/settings.py, backend/.env.example (commit or stash them, then merge)");
    if (projectId === "log-viewer")
      throw new MockError(409, "merge conflict in app/search.py; merge aborted, nothing changed");
    d.run.state = "merged";
    it.status = "done";
    it.notes = it.notes.filter((n) => n.key !== "Branch");
    it.notes.push({ key: "Evidence", text: `merged ${d.run.branch} (${today})` });
    doneToday++;
    emit(pushEvent("merged", projectId, `${id} merged · ${d.run.branch}`));
    emit(brainUse("baton", projectId, "write", `${noteFor(projectId)?.replace(/\.md$/, "") ?? "02_Projects/x"}_History.md`));
    return { ok: true };
  }
  if (action === "send-back") {
    const fb = String(b.feedback ?? "").trim();
    if (!fb) throw new MockError(400, "feedback is empty");
    d.run.state = "discarded";
    it.status = "ready";
    it.notes.push({ key: "Feedback", text: fb });
    emit(pushEvent("item_moved", projectId, `${id} sent back to Ready`));
    return { ok: true };
  }
  if (action === "discard") {
    const reason = String(b.reason ?? "").trim();
    d.run.state = "discarded";
    it.status = "blocked";
    it.notes = it.notes.filter((n) => n.key !== "Branch");
    it.notes.push({ key: "Blocked", text: `discarded by the owner: ${reason || "no reason given"}` });
    emit(pushEvent("item_moved", projectId, `${id} discarded`));
    return { ok: true };
  }
  throw new MockError(404, `unknown review action ${action}`);
}

/* ---------- stage 2: brain ---------- */

const noteFor = (projectId: string) => projects.find((p) => p.id === projectId)?.note ?? null;
const obsidian = (path: string) => `obsidian://open?vault=Brain&file=${encodeURIComponent(path.replace(/\.md$/, ""))}`;
const NOTE_OPS: BrainOp[] = ["read", "write", "review"];

const brainFeed: BrainEvent[] = [];

function feedEntry(tool: string, projectId: string, op: BrainOp, target: string, msAgo: number, session = ""): BrainEvent {
  const isNote = NOTE_OPS.includes(op) && target.endsWith(".md");
  return {
    ts: iso(msAgo),
    tool,
    session: tool === "baton" ? "" : session || (tool === "codex" ? "x-5b2c8d90" : "c-7f3a0b11"),
    project_id: projectId,
    project: projectName(projectId),
    op,
    target,
    origin: tool === "baton" ? "baton" : "session",
    obsidian_url: isNote ? obsidian(target) : "",
  };
}

/** Record one brain op in the feed and as a `brain` activity event ("<op> <target>"). */
function brainUse(tool: string, projectId: string, op: BrainOp, target: string): ActivityEvent {
  brainFeed.unshift(feedEntry(tool, projectId, op, target, 0));
  if (brainFeed.length > 60) brainFeed.length = 60;
  return pushEvent("brain", projectId, `${op} ${target}`);
}

[
  feedEntry("claude", "baton", "context", "all", 70 * SEC, "c-7f3a0b11"),
  feedEntry("claude", "baton", "read", "02_Projects/Baton/Baton.md", 65 * SEC, "c-7f3a0b11"),
  feedEntry("claude", "knowledge-base", "read", "02_Projects/KnowledgeBase/KnowledgeBase.md", 3 * MIN, "c-a19e4420"),
  feedEntry("claude", "knowledge-base", "search", "archive", 4 * MIN, "c-a19e4420"),
  feedEntry("codex", "pipeline-bot", "read", "02_Projects/DataPipeline/DataPipeline.md", 11 * MIN, "x-5b2c8d90"),
  feedEntry("claude", "website", "write", "02_Projects/Website/Website.md", 18 * MIN, "c-91be7c03"),
  feedEntry("claude", "website", "log", "08_Log/2026/2026-12-18.md", 18 * MIN, "c-91be7c03"),
  feedEntry("baton", "billing-service", "write", "02_Projects/BillingService/BillingService.md", 48 * MIN),
  feedEntry("claude", "billing-service", "read", "06_Knowledge/SQL Server backups.md", 52 * MIN, "c-0c4e55aa"),
  feedEntry("codex", "acme-api", "context", "all", 61 * MIN, "x-2d10f7e1"),
  feedEntry("codex", "acme-api", "read", "02_Projects/AcmeApi/AcmeApi.md", 60 * MIN, "x-2d10f7e1"),
  feedEntry("claude", "log-viewer", "search", "notes", 55 * MIN, "c-3d77e2b5"),
  feedEntry("claude", "baton", "review", "06_Knowledge/Digests/Go testing.md", 2 * HOUR, "c-4e1d9a20"),
  feedEntry("baton", "baton", "write", "02_Projects/Baton/Baton_History.md", 5 * HOUR),
].forEach((e) => brainFeed.push(e));
brainFeed.sort((a, b) => b.ts.localeCompare(a.ts));
// The newest few also exist as `brain` activity events, as on the server.
for (const e of brainFeed.slice(0, 4).reverse()) {
  pushEvent("brain", e.project_id, `${e.op} ${e.target}`, LOADED - new Date(e.ts).getTime());
}

const fakeBrain: [string, string, BrainOp, string][] = [
  ["claude", "baton", "read", "02_Projects/Baton/Baton.md"],
  ["claude", "knowledge-base", "write", "02_Projects/KnowledgeBase/KnowledgeBase.md"],
  ["codex", "pipeline-bot", "read", "02_Projects/DataPipeline/DataPipeline.md"],
  ["claude", "website", "read", "02_Projects/Website/Website.md"],
  ["claude", "baton", "write", "02_Projects/Baton/Baton.md"],
  ["codex", "acme-api", "read", "02_Projects/AcmeApi/AcmeApi.md"],
];
let brainIdx = 0;

function coverage(): ProjectCoverage[] {
  const stats: Record<string, [number, number, number, boolean]> = {
    // reads, writes, days since last commit, stale
    baton: [23, 6, 0.1, false],
    "acme-api": [9, 1, 0.3, false],
    "billing-service": [6, 2, 0.5, false],
    "log-viewer": [0, 0, 0.2, false],
    website: [14, 4, 0.4, false],
    "pipeline-bot": [7, 0, 1, true],
    "knowledge-base": [11, 3, 0.2, false],
    "mobile-app": [0, 0, 12, false],
    infra: [0, 0, 19, false],
  };
  return projects.map((p) => {
    const [reads, writes, days, stale] = stats[p.id] ?? [0, 0, 30, false];
    return {
      project_id: p.id,
      name: p.name,
      profile: p.profile,
      note: p.note ?? "",
      note_updated: p.note ? iso(p.id === "pipeline-bot" ? 44 * DAY : (p.lastMs ?? DAY) + 2 * HOUR) : null,
      reads_7d: reads,
      writes_7d: writes,
      last_commit: iso(days * DAY),
      stale: Boolean(p.note) && stale,
      suggestions: p.suggestions,
    };
  });
}

function brainResponse(): BrainResponse {
  return {
    health: {
      notes: 1739,
      folders: {
        "01_Context": 18,
        "02_Projects": 96,
        "04_Methodology": 14,
        "05_Reference": 11,
        "06_Knowledge": 73,
        "07_Inbox": 3,
        "08_Log": 184,
        "09_Archive": 1340,
      },
      today_log: 14,
      inbox: 3,
      conflicts: ["02_Projects/Baton/Baton 2.md"],
    },
    coverage: coverage(),
    usage: {
      sessions: 46,
      with_context: 39,
      with_write: 21,
      code_sessions_no_write: 7,
      top_notes: [
        { note: "02_Projects/Baton/Baton.md", reads: 23 },
        { note: "02_Projects/Website/Website.md", reads: 14 },
        { note: "02_Projects/KnowledgeBase/KnowledgeBase.md", reads: 11 },
        { note: "01_Context/Working style.md", reads: 9 },
        { note: "02_Projects/AcmeApi/AcmeApi.md", reads: 9 },
      ],
    },
    feed: brainFeed.slice(0, 40),
  };
}

/* ---------- live events ---------- */

type Listener = (e: ActivityEvent) => void;
const listeners = new Set<Listener>();
function emit(ev: ActivityEvent) {
  for (const l of listeners) l(ev);
}

const fakeEvents: [ActivityKind, string, string][] = [
  ["agent_state", "knowledge-base", "Claude session c-a19e4420 working · Bash pytest"],
  ["gate_pass", "baton", "Gate passed · 7 checks in 14 s"],
  ["session_start", "acme-api", "Session started · Codex gpt-5.6-luna"],
  ["item_moved", "website", "T-22 moved to In progress"],
  ["session_end", "baton", "Session ended · Claude Opus · $2.18"],
  ["brain", "baton", "Log line written to 08_Log"],
  ["gate_pass", "website", "Gate passed · 5 checks in 9 s"],
];
let fakeIdx = 0;

export function mockEvents(onEvent: Listener): () => void {
  listeners.add(onEvent);
  const t = window.setInterval(() => {
    const f = fakeEvents[fakeIdx++ % fakeEvents.length]!;
    onEvent(pushEvent(f[0], f[1], f[2]));
  }, 8000);
  // Brain traffic is denser than other activity, so the Network wires visibly pulse.
  const tb = window.setInterval(() => {
    const f = fakeBrain[brainIdx++ % fakeBrain.length]!;
    onEvent(brainUse(f[0], f[1], f[2], f[3]));
  }, 3500);
  return () => {
    listeners.delete(onEvent);
    window.clearInterval(t);
    window.clearInterval(tb);
  };
}


/* ---------- stage 3: auth, connectors, devices (server role only) ---------- */

const b64u = (s: string) => btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");

let passkeys: PasskeyInfo[] = [
  { id: "pk-1", name: "MacBook Touch ID", created: iso(40 * DAY), last_used: iso(2 * HOUR) },
  { id: "pk-2", name: "iPhone", created: iso(12 * DAY), last_used: null },
];
let recoveryLeft = 10;
let failures = 0;
const LOCK_S = 15 * 60;

function me(): AuthMe {
  return {
    role: mockRole,
    identity: mockIdentity,
    user: signedIn ? { email: "you@example.com" } : null,
    passkeys: signedIn ? passkeys : [],
    totp: true,
    totp_login: mockIdentity === "access",
    recovery_left: recoveryLeft,
  };
}

function secondFactor(ok: boolean): unknown {
  if (failures >= 5) throw new MockError(429, "too many attempts", LOCK_S);
  if (!ok) {
    failures++;
    if (failures >= 5) throw new MockError(429, "too many attempts", LOCK_S);
    throw new MockError(401, "that did not work");
  }
  failures = 0;
  signedIn = true;
  return { ok: true };
}

function authRoute(method: string, p: string[], b: Record<string, unknown>): unknown {
  if (!isServer) throw new MockError(404, "not found"); // local role: no /auth at all
  const [, a, x, y] = p;
  if (method === "GET" && a === "me") return me();
  if (method !== "POST") throw new MockError(404, "not found");
  if (a === "passkey" && x === "begin")
    return {
      publicKey: {
        challenge: b64u("mock-challenge"),
        timeout: 60000,
        rpId: "baton.example.net",
        allowCredentials: passkeys.map((k) => ({ type: "public-key", id: b64u(k.id) })),
        userVerification: "preferred",
      },
    };
  if (a === "stepup" && x === "begin") {
    if (!signedIn) throw new MockError(401, "login required");
    return { publicKey: { challenge: b64u("mock-stepup"), timeout: 60000, rpId: "baton.example.net", userVerification: "required" } };
  }
  if (a === "stepup" && x === "finish") {
    if (!signedIn) throw new MockError(401, "login required");
    stepUpFinished();
    return { ok: true, valid_seconds: 300 };
  }
  if (a === "passkey" && x === "finish") {
    if (mockIdentity === "passkey") {
      // without Access a passkey is outside the code lockout and a failure does not count (T-54)
      if (typeof b.id !== "string" || b.id === "") throw new MockError(401, "login failed");
      signedIn = true;
      return { ok: true };
    }
    return secondFactor(typeof b.id === "string" && b.id !== "");
  }
  if (a === "totp") {
    if (mockIdentity === "passkey") throw new MockError(403, "authenticator codes do not sign in without Cloudflare Access");
    return secondFactor(String(b.code ?? "") === "123456");
  }
  if (signedIn && ((a === "recovery" && x === "regenerate") || (a === "passkey" && (x === "register" || y === "remove")))) {
    // T-54 review: who can sign in changes only from a passkey session with a passkey check from the last 5 minutes
    const c = passkeyCheck();
    if (!c.session) throw new MockError(403, "this session was not signed in with a passkey: sign out and sign in again with your passkey to change passkeys or recovery codes");
    if (!c.fresh) throw new MockError(403, "step-up: confirm with your passkey again (a passkey check within the last 5 minutes is needed)");
  }
  if (a === "recovery" && x === "regenerate") {
    if (!signedIn) throw new MockError(401, "login required");
    recoveryLeft = 10;
    return { codes: Array.from({ length: 10 }, (_, i) => `rc${i}a-${(7919 * (i + 3)).toString(36)}-${(104729 * (i + 5)).toString(36)}`) };
  }
  if (a === "recovery") {
    const ok = String(b.code ?? "") === "abcd-efgh-ijkl";
    const r = secondFactor(ok);
    recoveryLeft = Math.max(0, recoveryLeft - 1);
    return r;
  }
  if (a === "passkey" && x === "register" && y === "begin") {
    pendingPasskeyName = String(b.name ?? "").trim() || "This device";
    return {
      publicKey: {
        challenge: b64u("mock-register"),
        rp: { name: "Baton", id: "baton.example.net" },
        user: { id: b64u("owner"), name: "you@example.com", displayName: String(b.name ?? "") },
        pubKeyCredParams: [{ type: "public-key", alg: -7 }],
      },
    };
  }
  if (a === "passkey" && x === "register" && y === "finish") {
    passkeys = [...passkeys, { id: `pk-${passkeys.length + 1}`, name: pendingPasskeyName, created: iso(0), last_used: null }];
    return { ok: true };
  }
  if (a === "passkey" && x && y === "remove") {
    if (!passkeys.some((k) => k.id === x)) throw new MockError(404, "unknown passkey");
    if (passkeys.length === 1) throw new MockError(409, "this is the last passkey; add another first");
    passkeys = passkeys.filter((k) => k.id !== x);
    return { ok: true };
  }
  if (a === "logout" || a === "logout-all") {
    signedIn = false;
    return { ok: true };
  }
  throw new MockError(404, "not found");
}
let pendingPasskeyName = "New passkey";

/** `&fresh=1` (server role): a fresh install, for the Setup checklist. */
const fresh = params.get("fresh") === "1";
const connectors: Connector[] = initialConnectors(fresh);

const devices: Device[] = fresh
  ? []
  : [
      { id: "d-1", name: "Mac", created: iso(21 * DAY), last_seen: iso(12 * 1000), revoked: false, online: true },
      { id: "d-2", name: "mini-2019", created: iso(90 * DAY), last_seen: iso(60 * DAY), revoked: true },
    ];

/** Home move and upload (stage 3): the server answers 409, the Mac's UI does it. */
function homeRoute(method: string, p: string[], b: Record<string, unknown>): unknown {
  const [, a, x, y, z] = p;
  if (isServer && a === "projects" && x && y === "home") {
    if (method === "GET" && z === "commands") return { command: placementCommand(x, p[5] ?? "") };
    if (method === "POST") {
      const mac = macTarget(x);
      if (mac) return queuePlacement(x, mac, z ?? "", b);
    }
  }
  if (method === "POST" && a === "projects" && x && y === "home") {
    if (isServer) throw new MockError(409, `${z} runs on the Mac: open its Baton or run \`baton home ${z}\` there`);
    const pr = projects.find((pp) => pp.id === x) ?? extraAsProject(x);
    if (!pr) throw new MockError(404, "project not found");
    if (z === "upload") {
      if (b.on) uploadOn.add(x);
      else uploadOn.delete(x);
      return { ok: true, upload: Boolean(b.on), message: b.on ? `${pr.name}: metadata uploads on (items without paths or code, runs, gates)` : `${pr.name}: uploads off, only totals leave this Mac` };
    }
    // knowledge-base has an origin in an org the server adopts from (home): the preview proposes adopting it,
    // `create: true` makes a new baton/ repo instead. Every other project is created as before.
    if (z === "preview" && pr.name === "tools/baton-kit") throw new MockError(502, "the server did not answer: forgejo.tailnet.example timed out");
    const adoptable = pr.name === "knowledge-base" && b.create !== true;
    const preview = {
      project: pr.name,
      path: pr.path,
      remote: adoptable ? "" : `ssh://git@forgejo.tailnet.example:2222/baton/${pr.name}.git`,
      adopt: adoptable,
      target: adoptable ? `home/${pr.name}` : "",
      adopt_from: adoptable ? "origin" : "",
      can_create: adoptable,
      branches: ["main"],
      skipped: [],
      refusals: pr.profile === "work" ? ["work projects stay on the Mac"] : pr.name === "website" ? BASE_REFUSAL : [],
      can_move: pr.profile !== "work" && pr.name !== "website",
      command: `baton home move ${pr.name}`,
      digest: `pv-${x}-${adoptable ? "adopt" : "create"}`,
    };
    if (z === "preview") return preview;
    if (z === "move") {
      if (!b.confirm || !b.preview) throw new MockError(400, 'a home move needs {"confirm": true, "preview": "<digest>"} from the preview');
      if (b.preview !== preview.digest) throw new MockError(409, "the project changed since the preview; check the new preview and confirm again");
      if (!preview.can_move) throw new MockError(409, preview.refusals.join("; "));
      movedHome.add(x);
      dispatchHeld.add(x); // a moved project starts held
      const key = preview.adopt ? preview.target : `baton/${pr.name}`;
      // A repo the move created has no branch protection yet; an adopted one is assumed to have it.
      const warnings = preview.adopt
        ? []
        : [
            `${key}: branch main is not protected, so a leaked agent credential could rewrite or delete it. Baton's Forgejo bot has no admin rights and cannot set this. Do this by hand in https://forgejo.tailnet.example/${key}/settings/branches: Settings > Branches > add a rule for main and turn off force push and deletion.`,
          ];
      return { ok: true, key, server_project_id: `srv-${x}`, warnings, message: `${pr.name} is now homed on the server as ${key}; its backlog is written there` };
    }
  }
  return undefined;
}

/* ---- T-37: placement of a Mac project from the server: satellite commands the Mac answers later ---- */

/** `&macdelay=3000`: how long the Mac takes to answer a placement command (ms); the default is quick. */
const macDelay = Number(params.get("macdelay") ?? "600");

interface MacTarget {
  name: string;
  profile: Profile;
  totalsOnly: boolean;
}

/** A project the server shows as a Mac project (not server-homed); undefined for anything else. */
function macTarget(id: string): MacTarget | undefined {
  if (id === MAC_TOTALS_PID) return { name: "work-3", profile: "work", totalsOnly: true };
  if (id === MAC_PID) return { name: "order-tracker", profile: "private", totalsOnly: false };
  if (id === MAC_GARDEN_PID) return { name: "garden_planner", profile: "private", totalsOnly: false };
  const pr = projects.find((pp) => pp.id === id) ?? extraAsProject(id);
  if (!pr || homeOf(id) !== "mac" || movedHome.has(id)) return undefined;
  return { name: stoppedCopying.has(id) ? pseudonymOf(id) : pr.name, profile: pr.profile, totalsOnly: stoppedCopying.has(id) };
}

const stoppedCopying = new Set<string>();
const pseudonymOf = (id: string): string => `work-${(id.length % 9) + 4}`;

interface PlacementCmd {
  cmd: MacCommand;
  project: string;
  readyAt: number;
  /** what the Mac answers when it gets to it */
  answer: () => Pick<MacCommand, "state" | "result" | "preview" | "move">;
  /** the Mac did it (a move or "stop copying" withdraws the project's row) but its ack has not reached the server */
  done?: ReturnType<PlacementCmd["answer"]>;
}
const placementCmds = new Map<string, PlacementCmd>();

const PLACEMENT_KIND: Record<string, string> = { preview: "home_preview", move: "home_move", upload: "upload" };

function queuePlacement(id: string, mac: MacTarget, what: string, b: Record<string, unknown>): QueuedResponse {
  const kind = PLACEMENT_KIND[what];
  if (!kind) throw new MockError(404, "unknown action");
  if (mac.totalsOnly)
    throw new MockError(409, `${mac.name} has uploads off, so the server knows it only as a pseudonym: change it on Mac`);
  if (macOffline) throw new MockError(409, "Mac is offline: placement changes need it online, try again when it is back");
  if (mac.profile === "work" && kind !== "upload") throw new MockError(409, `${mac.name}: Work projects stay on the Mac`);
  if (kind === "upload") {
    if (mac.profile !== "work") throw new MockError(409, `${mac.name} is not a Work project: uploads apply to Work projects only`);
    if (b.on) throw new MockError(409, `${mac.name}: copying details is switched on on Mac, not from the server`);
  }
  if (kind === "home_move" && (!b.confirm || !b.preview)) throw new MockError(400, 'a home move needs {"confirm": true, "preview": "<digest>"} from the preview');
  const cmd: MacCommand = { id: `c-${nextCmd++}`, kind, state: "queued", result: "", created: iso(0), acked: null, waiting: false };
  const digest = `pv-${id}-${b.create === true ? "new" : "create"}`;
  const answer: PlacementCmd["answer"] = () => {
    if (kind === "upload") {
      stoppedCopying.add(id);
      return { state: "applied", result: `ok: ${mac.name}: uploads off, only totals leave this Mac` };
    }
    if (kind === "home_preview") {
      if (mac.name === "garden_planner") return { state: "failed", result: "error: git status failed: exit status 128" };
      const refused = mac.name === "infra-bot" ? ["uncommitted changes; commit or stash them first"] : [];
      return {
        state: "applied",
        result: "preview ready",
        preview: {
          project: mac.name, path: "", remote: "", adopt: false, target: `baton/${mac.name}`, adopt_from: "", can_create: false,
          branches: ["main"], skipped: ["baton/T-1"], refusals: refused, can_move: refused.length === 0,
          command: `baton home move ${mac.name} --yes`, digest,
        },
      };
    }
    if (b.preview !== digest || mac.name === "order-tracker")
      return { state: "failed", result: "refused: the project changed since the preview; preview it again and confirm again" };
    movedHome.add(id);
    dispatchHeld.add(id); // a moved project starts held
    const key = `baton/${mac.name}`;
    return {
      state: "applied",
      result: `${mac.name} is now homed on the server as ${key}; its backlog is written there`,
      move: {
        key, server_project_id: `srv-${id}`, message: `${mac.name} is now homed on the server as ${key}; its backlog is written there`,
        warnings: [`${key}: branch main is not protected, so a leaked agent credential could rewrite or delete it.`],
      },
    };
  };
  placementCmds.set(cmd.id, { cmd, project: id, readyAt: Date.now() + macDelay, answer });
  return { ok: true, queued: true, command: { ...cmd }, message: "queued for Mac" };
}

/** GET /api/projects/{id}/home/commands/{cid}: the Mac answers once its delay has passed. */
function placementCommand(id: string, cid: string): MacCommand {
  const c = placementCmds.get(cid);
  if (!c || c.project !== id) throw new MockError(404, "no such command for this project");
  if (c.cmd.state === "queued" && Date.now() >= c.readyAt) {
    if (!c.done && c.cmd.kind !== "home_preview") {
      // The Mac did the change: the project's row is withdrawn from the server's list at once, but the
      // ack comes with the next poll. A poll in between must still find the command (running, not 404).
      c.done = c.answer();
      c.cmd.running = true;
      emit(pushEvent("backlog", id, "Mac applied a command"));
      return { ...c.cmd };
    }
    Object.assign(c.cmd, c.done ?? c.answer(), { running: false, acked: new Date().toISOString() });
    emit(pushEvent("backlog", id, "Mac applied a command"));
  }
  return { ...c.cmd };
}

/** the preview of a project with a secret in its history: the move is refused (T-36 bulk test) */
const BASE_REFUSAL = ["gitleaks: a secret in the history of main (commit 3f2a9c1); rewrite it or rotate the key first"];

/** An extra (quiet) project in the shape the home route needs. */
function extraAsProject(id: string): Pick<MockProject, "id" | "name" | "profile" | "path"> | undefined {
  const x = EXTRA_PROJECTS.find((e) => e.id === id);
  return x && { id: x.id, name: x.name, profile: x.profile, path: `~/${x.profile === "work" ? "code/work" : "code/private"}/${x.name}` };
}

/** T-56: projects whose unattended runs may use the web tools */
const agentWeb = new Set<string>();

function serverRoute(method: string, p: string[], b: Record<string, unknown>): unknown {
  const [, a, x, y] = p;
  if (method === "POST" && a === "projects" && x && y === "agent-web") {
    if (!hasServerHome(x)) throw new MockError(409, `${x} is not homed on this server; its agents' web tools are not set here`);
    if (typeof b.allowed !== "boolean") throw new MockError(400, 'body must be {"allowed": true|false}');
    if (b.allowed && noPasskey) throw new MockError(403, "allowing web tools for agents needs a session signed in with a passkey: sign out and sign in again with your passkey");
    if (b.allowed) agentWeb.add(x);
    else agentWeb.delete(x);
    return { ok: true, agent_web: b.allowed };
  }
  if (method === "POST" && a === "projects" && x === "dispatch-hold" && !y) {
    // T-43 bulk: every project gets a result; allowing needs a passkey session
    const ids = Array.isArray(b.ids) ? b.ids.map(String) : [];
    if (typeof b.hold !== "boolean" || ids.length === 0) throw new MockError(400, 'body must be {"ids": ["..."], "hold": true|false}');
    if (!b.hold && noPasskey) throw new MockError(403, NEED_PASSKEY);
    const results = [...new Set(ids)].map((id) => {
      const name = projects.find((pp) => pp.id === id)?.name ?? EXTRA_PROJECTS.find((e) => e.id === id)?.name ?? id;
      if (!hasServerHome(id)) return { id, name, ok: false, error: `${name} is not homed on this server; its agents are not held here` };
      if (b.hold) dispatchHeld.add(id);
      else dispatchHeld.delete(id);
      return { id, name, ok: true, dispatch_hold: b.hold };
    });
    return { results };
  }
  if (method === "POST" && a === "projects" && x && y === "dispatch-hold") {
    if (!hasServerHome(x)) throw new MockError(409, `${x} is not homed on this server; its agents are not held here`);
    if (typeof b.hold !== "boolean") throw new MockError(400, 'body must be {"hold": true|false}');
    if (!b.hold && noPasskey) throw new MockError(403, NEED_PASSKEY);
    if (b.hold) dispatchHeld.add(x);
    else dispatchHeld.delete(x);
    return { ok: true, dispatch_hold: b.hold };
  }
  if (method === "POST" && a === "projects" && x === "adopt" && !y) {
    // T-49: preview without confirm; applying needs a passkey session and the preview's digest
    const repo = typeof b.repo === "string" ? b.repo : "";
    if (!repo.trim()) throw new MockError(400, 'body must be {"repo": "owner/name", "confirm": false|true}');
    const rep = adoptReport(repo);
    if (b.confirm !== true) return rep;
    if (noPasskey) throw new MockError(403, NEED_PASSKEY_ADOPT);
    if (typeof b.digest !== "string" || !b.digest.trim()) throw new MockError(400, "confirming needs the digest of the preview you looked at: check the repo again first");
    if ((rep.refusals as string[]).length > 0) throw new MockError(422, `adopt refused: ${(rep.refusals as string[]).join("; ")}`);
    if (b.digest !== rep.digest) throw new MockError(409, "the repo changed since the preview; look at it again");
    const stale = pendingMoves.findIndex((m) => m.key === String(rep.key) && m.stale);
    if (stale >= 0) pendingMoves.splice(stale, 1); // a stale pending move is replaced by the adoption
    const id = `x-adopt-${String(rep.name)}`;
    EXTRA_PROJECTS.push({ id, name: String(rep.name), profile: "private", lastMs: 0, note: null, counts: {}, week: null });
    adoptedIds.add(id);
    dispatchHeld.add(id);
    return { ...rep, applied: true, project_id: id };
  }
  if (method === "GET" && a === "projects" && x === "pending-moves" && !y) return { moves: pendingMoves, ttl_minutes: 60 };
  if (method === "POST" && a === "projects" && x === "pending-moves" && y === "cancel") {
    const i = pendingMoves.findIndex((m) => m.key.toLowerCase() === String(b.key ?? "").toLowerCase());
    if (i < 0) throw new MockError(404, `no pending home move matches "${String(b.key ?? "")}"`);
    const pm = pendingMoves[i];
    if (pm?.cloning) throw new MockError(409, `the move of ${pm.key}: the server is cloning it now; try again in a few minutes`);
    return pendingMoves.splice(i, 1)[0];
  }
  if (method === "GET" && a === "devices") return { devices };
  if (method === "POST" && a === "devices" && x && y === "revoke") {
    const d = devices.find((k) => String(k.id) === x);
    if (!d) throw new MockError(404, "device not found");
    d.revoked = true;
    return { ok: true };
  }
  void b;
  return undefined;
}

const setupState: SetupMockState = {
  server: isServer,
  get sat() {
    return isSat;
  },
  fresh,
  connectors,
  devices,
  passkeys: () => passkeys.length,
};

/* ---------- router ---------- */

class MockError extends Error {
  readonly status: number;
  readonly retryAfter: number | null;
  constructor(status: number, message: string, retryAfter: number | null = null) {
    super(message);
    this.status = status;
    this.retryAfter = retryAfter;
  }
}

const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

export async function mockFetch<T>(method: "GET" | "POST" | "PUT" | "DELETE", path: string, body?: unknown): Promise<T> {
  await sleep(90 + Math.random() * 120);
  const url = new URL(path, "http://mock");
  const p = url.pathname.split("/").filter(Boolean).map(decodeURIComponent); // ["api", ...]
  const q = url.searchParams;
  const b = (body ?? {}) as Record<string, unknown>;
  if (isServer && expireMs > 0 && Date.now() - loadedAt > expireMs) signedIn = false;
  if (p[0] === "auth") return clone(authRoute(method, p, b)) as T;
  // A server-role instance answers 401 to every /api call without a session.
  if (isServer && !signedIn) throw new MockError(401, "login required");
  if (p[1] === "ask") {
    // Ask exists on the server role only: a local instance answers 404 like the real one
    if (!isServer) throw new MockError(404, "not found");
    return clone(await askRoute(method, p, method === "GET" ? { q: q.get("q") ?? "" } : b, askHooks)) as T;
  }
  if (p[1] === "engines") return clone(enginesRoute(method, p, b)) as T;
  if (p[1] === "routines") return clone(await routinesRoute(method, p, b)) as T;
  if (p[1] === "autopilot") return clone(await autopilotRoute(method, p, b)) as T;
  if (p[1] === "plugins") return clone(pluginsRoute(method, p, b)) as T;
  if (p[1] === "review-queue") return clone(reviewQueueRoute(method, p, b)) as T;
  const setupRes = setupRoute(setupState, (st, msg) => new MockError(st, msg), method, p, b);
  if (setupRes !== undefined) return clone(setupRes) as T;
  const graphRes = graphRoute(method, p, q, (st, msg) => new MockError(st, msg));
  if (graphRes !== undefined) return clone(graphRes) as T;
  const vis = visibilityRoute(method, p, b);
  if (vis !== undefined) return clone(vis) as T;
  const res = homeRoute(method, p, b) ?? (isServer ? (serverRoute(method, p, b) ?? route(method, p, q, b)) : route(method, p, q, b));
  return clone(res) as T;
}

/** Writable projects the Ask picker offers: server-homed ones and the Mac's (never Work or totals-only). */
const askHooks: AskHooks = {
  projects: () => [
    ...projects
      .filter((pp) => pp.id in SERVER_HOMED && pp.profile === "private")
      .map((pp) => ({ id: pp.id, name: pp.name, where: "VM" })),
    { id: MAC_PID, name: "order-tracker", where: "Mac", mac: true },
  ],
  add: (projectId, title, size) => {
    const proj = projects.find((pp) => pp.id === projectId);
    if (!proj) return null;
    const it = item(proj.id, nextTaskId(proj.id), title, "ready", { priority: null, tags: [], owner: "agent", size: size as Size });
    backlog.push(it);
    emit(pushEvent("item_added", proj.id, `${it.id} added: ${it.title}`));
    return it;
  },
  err: (status, message) => new MockError(status, message),
};

/* ---------- one-off start times and reminders (T-79) ---------- */

// `&badstart=1`: T-12 carries a start time nobody can read.
if (params.get("badstart") === "1") backlog.find((i) => i.project_id === "billing-service" && i.id === "T-12")?.notes.push({ key: "Start-at", text: "next full moon" });

let nextReminderId = 2;
const pendingReminders: Reminder[] = [];
const sentReminders: Reminder[] = [{ id: 1, project: "", item: "", text: "Renew the wildcard certificate", due: "2026-12-18 09:00" }];

/** A stand-in for schedule.ParseWhen: the forms the tests type, at the same refusals. */
function mockWhen(when: string): string {
  const m = /^(?:(tomorrow|friday) ?)?(?:at )?(\d{1,2}:\d{2})?$|^in (\d+) (hours|days)$/i.exec(when.trim());
  if (!m || !when.trim()) {
    throw new MockError(400, `invalid: "${when}" is not a time I understand (examples: 02:00, Friday, tomorrow 14:00, in 2 hours, 2026-12-31 18:00)`);
  }
  return `2026-12-25 ${(m[2] ?? "09:00").padStart(5, "0")}`;
}

function setStartAt(projectId: string, id: string, when: string): { item: BacklogItem } {
  const it = backlog.find((i) => i.project_id === projectId && i.id === id);
  if (!it) throw new MockError(400, `invalid: no item ${id}`);
  if (when.trim()) {
    const at = mockWhen(when);
    if (it.status !== "ready") throw new MockError(400, `invalid: ${id} is not a task in Ready`);
    if (it.tags.includes("held")) throw new MockError(400, `invalid: ${id} is tagged #held, it starts only when you press Run`);
    it.notes = [...it.notes.filter((n) => n.key !== "Start-at"), { key: "Start-at", text: at }];
  } else {
    it.notes = it.notes.filter((n) => n.key !== "Start-at");
  }
  return { item: it };
}

function addReminder(b: Record<string, unknown>): { id: number; due: string } {
  const due = mockWhen(String(b.when ?? ""));
  const r = { id: nextReminderId++, project: String(b.project ?? ""), item: String(b.item ?? ""), text: String(b.text ?? "").trim(), due };
  pendingReminders.push(r);
  return { id: r.id, due };
}

function route(method: string, p: string[], q: URLSearchParams, b: Record<string, unknown>): unknown {
  const [, a, x, y, z] = p;
  if (method === "GET") {
    switch (a) {
      case "overview":
        return overview();
      case "needs-you":
        return {
          decisions: decisionsOpen(),
          proposals,
          new_projects: newProjects,
          waiting: waitingSessions(),
          reviews: reviewsReady(),
        };
      case "backlog": {
        refreshWaiting();
        const proj = q.get("project");
        const st = q.get("status");
        return {
          items: [...backlog, ...macBacklog()].filter((i) => (!proj || i.project_id === proj) && (!st || i.status === st)),
        };
      }
      case "projects": {
        if (!x) return { projects: projectRows(), not_in_baton: notInBaton(), mac_unknown: isServer };
        const pr = projects.find((pp) => pp.id === x);
        if (!pr) {
          const extra = extraDetail(x ?? "");
          if (extra) return extra;
          throw new MockError(404, "project not found");
        }
        const ov = overview().projects.find((pp) => pp.id === pr.id);
        const detail: ProjectDetail = {
          project: {
            id: pr.id,
            name: pr.name,
            profile: pr.profile,
            work: pr.profile === "work",
            stack: pr.stack,
            status: pr.status,
            current: ov?.current ?? null,
            last_activity: pr.lastMs === null ? null : iso(pr.lastMs),
            tool: pr.tool,
            decisions: ov?.decisions ?? 0,
            path: pr.path,
            tracked: true,
          },
          brain: pr.note ? { note: pr.note, status_excerpt: pr.excerpt, updated: iso(DAY) } : null,
          policy: policyFor(pr.id),
          gate_runs: gateRuns(pr.id),
          home: homeOf(pr.id),
          upload: pr.profile === "work" ? pr.id === "acme-api" : false,
          sync: isServer ? (SERVER_HOMED[pr.id] ?? null) : null,
        };
        if (isServer && pr.id in SERVER_HOMED) {
          detail.dispatch_hold = dispatchHeld.has(pr.id);
          // website lives in an adopted org; the others were created in the server's own.
          detail.repo = pr.id === "website" ? `labs/${pr.name}` : `baton/${pr.name}`;
          detail.base_branch = pr.id === "website" ? "dev" : "main";
        }
        if (isSat || isServer) {
          const work = pr.profile === "work";
          const moved = movedHome.has(pr.id) || (isServer && pr.id in SERVER_HOMED);
          detail.home_actions = {
            can_move: isSat && !work && !moved,
            move_note: isServer ? "home moves start on the Mac" : moved ? "already homed on the server" : work ? "work projects stay on the Mac" : "",
            move_command: `baton home move ${pr.name}`,
            work_profile: work,
            can_set_upload: work && !isServer,
            upload: uploadOn.has(pr.id),
          };
          if (moved) detail.home = "server";
        }
        return detail;
      }
      case "cost":
        return costReport(q.get("since") ?? "7d", (q.get("by") as CostBy | null) ?? "project");
      case "metrics":
        return metricsReport(Number(q.get("days") ?? 30), params.get("norun") === "1", isServer, params.get("oneweek") === "1");
      case "sessions": {
        const n = Number(q.get("n") ?? 10);
        return { sessions: topSessions.slice(0, n).map((t, i) => (isServer ? { ...t, where: i % 3 === 1 ? "VM" : "Mac" } : t)) };
      }
      case "timeline":
        return { days: buildTimeline(Number(q.get("days") ?? 30)) };
      case "activity":
        return { events: activity.slice(0, Number(q.get("limit") ?? 50)) };
      case "knowledge":
        return { projects: knowledge() };
      case "agents":
        return { sessions: liveSessions() };
      case "system":
        return systemStatus();
      case "reminders":
        return { reminders: pendingReminders, sent: sentReminders, time_zone: "Europe/Prague" };
      case "dispatch":
        return dispatchStatus();
      case "runs":
        if (x && y === "log") return runLogRoute(x, q, runs, isServer);
        return runHistoryRoute(q, runs, backlog, isServer);
      case "reviews": {
        const d = reviewDetails.get(key(x ?? "", y ?? ""));
        if (!d || d.run.state !== "review") throw new MockError(404, "no review for this item");
        return d;
      }
      case "brain":
        return brainResponse();
    }
  }
  if (method === "POST") {
    if (a === "dispatch" && x === "breaker" && y === "reset") {
      const did = breakerTripped || breakerSkipped;
      breakerTripped = false;
      breakerSkipped = false;
      return { ok: true, reset: did };
    }
    if (a === "dispatch" && (x === "pause" || x === "resume")) {
      dispatchPaused = x === "pause";
      return { ok: true };
    }
    if (a === "runs" && x && y && z === "retry") {
      const it = backlog.find((i) => i.project_id === x && i.id === y);
      if (!it) throw new MockError(404, "item not found");
      if (it.status !== "blocked") throw new MockError(409, `${y} is not Blocked`);
      it.status = "ready";
      it.notes = it.notes.filter((n) => n.key !== "Blocked" && n.key !== "Branch" && n.key !== "Run");
      const run = runNow(x, y);
      run.retry_of = "r-0099";
      return { run };
    }
    if (a === "runs" && x && y) return { run: runNow(x, y) };
    if (a === "reviews" && x && y && z) return reviewAction(x, y, z, b);
    if (a === "decisions" && x && y) {
      const it = backlog.find((i) => i.project_id === x && i.id === y && i.status === "needs_decision");
      if (!it) throw new MockError(404, "decision not found");
      const answer = String(b.answer ?? "").trim();
      if (!answer) throw new MockError(400, "answer is empty");
      // Test hooks mirroring the server: "!fail" is a failed retro apply (422,
      // decision stays open), "!warn" a saved answer whose brain entry failed.
      if (answer === "!fail") throw new MockError(422, "decision not saved: retro: kit/workflow.md does not apply");
      it.status = "done";
      it.notes.push({ key: "Decision", text: `${answer} (${new Date().toISOString().slice(0, 10)})` });
      emit(pushEvent("decision_answered", it.project_id, `${it.id} answered: ${answer}`));
      if (answer === "!warn") return { ok: true, warning: "decision saved, follow-up failed: brain note locked" };
      return { ok: true };
    }
    if (a === "items" && !x) {
      const r = b as unknown as NewItemRequest;
      const proj = projects.find((pp) => pp.id === r.project);
      if (!proj) throw new MockError(400, "unknown project");
      if (!r.title?.trim()) throw new MockError(400, "title is empty");
      const it = item(proj.id, nextTaskId(proj.id), r.title.trim(), "ready", {
        priority: r.priority,
        tags: r.tags ?? [],
        owner: r.owner,
        size: r.size,
      });
      backlog.push(it);
      emit(pushEvent("item_added", proj.id, `${it.id} added: ${it.title}`));
      return { item: it };
    }
    if (a === "items" && x && y && z === "start-at") return setStartAt(x, y, String(b.when ?? ""));
    if (a === "reminders" && !x) return addReminder(b);
    if (a === "reminders" && y === "cancel") {
      const i = pendingReminders.findIndex((r) => r.id === Number(x));
      if (i < 0) throw new MockError(404, "not found");
      pendingReminders.splice(i, 1);
      return { ok: true };
    }
    if (a === "items" && x && y && z === "comments") {
      const text = typeof b.text === "string" ? b.text.trim() : "";
      if (!text) throw new MockError(400, "a comment is 1 to 2000 characters");
      if (text === "!fail") throw new MockError(409, "backlog changed on disk, try again");
      const it = backlog.find((i) => i.project_id === x && i.id === y);
      if (!it) throw new MockError(404, "item not found");
      (it.comments ??= []).push({ by: "owner", at: new Date().toISOString().slice(0, 16).replace("T", " "), text });
      emit(pushEvent("item_comment", it.project_id, `${it.id} ${it.title}: comment by owner`));
      return { item: it };
    }
    if (a === "items" && x && y && z === "move") {
      const it = backlog.find((i) => i.project_id === x && i.id === y);
      if (!it) throw new MockError(404, "item not found");
      it.status = b.status as ItemStatus;
      if (typeof b.note === "string" && b.note) it.notes.push({ key: "Note", text: b.note });
      if (it.status === "done") doneToday++;
      refreshWaiting();
      emit(pushEvent("item_moved", it.project_id, `${it.id} moved to ${it.status.replace("_", " ")}`));
      return { item: it };
    }
    if (a === "proposals" && x && (y === "accept" || y === "dismiss")) {
      const pr = proposals.find((pp) => pp.id === x);
      if (!pr) throw new MockError(404, "proposal not found");
      proposals = proposals.filter((pp) => pp.id !== x);
      if (y === "accept") {
        const it = item(pr.project_id, nextTaskId(pr.project_id), pr.title, "ready", {
          priority: pr.severity === "high" ? "p1" : "p2",
          tags: ["audit", pr.check],
          owner: "agent",
        });
        backlog.push(it);
        emit(pushEvent("item_added", pr.project_id, `${it.id} added from audit`));
      }
      return { ok: true };
    }
    if (a === "projects" && x) {
      if (y === "track" || y === "ignore") {
        const np = [...newProjects, ...ignoredProjects].find((n) => n.id === x);
        newProjects = newProjects.filter((n) => n.id !== x);
        ignoredProjects = ignoredProjects.filter((n) => n.id !== x);
        if (y === "ignore" && np) ignoredProjects.push(np);
        if (y === "track" && np) {
          projects.push({
            id: np.id,
            name: np.name,
            profile: np.profile,
            stack: np.stack,
            path: np.path,
            status: "idle",
            tool: null,
            lastMs: null,
            currentId: null,
            progress: 0,
            note: null,
            excerpt: "",
            suggestions: [],
          });
          if (!np.has_git) {
            backlog.push(
              decision(
                np.id,
                "D-1",
                "Put under local git",
                "p2",
                0,
                "Folder has a manifest but no git repo.",
                ["(a) git init locally", "(b) Leave as is"],
                "(a), gates and history need a repo.",
              ),
            );
          }
        }
        return { ok: true };
      }
      if (y === "brain") {
        const pr = projects.find((pp) => pp.id === x);
        if (!pr) throw new MockError(404, "project not found");
        pr.note = String(b.note ?? "");
        pr.excerpt = "Linked just now. Status section will sync on the next scan.";
        pr.suggestions = [];
        emit(pushEvent("brain", pr.id, `Linked to ${pr.note}`));
        return { ok: true };
      }
      if (y === "policy") {
        const pol = policyFor(x).find((pp) => pp.check === b.check);
        if (!pol) throw new MockError(404, "check not found");
        if (pol.locked) throw new MockError(400, "check is always blocking");
        pol.blocking = Boolean(b.blocking);
        return { ok: true };
      }
    }
  }
  throw new MockError(404, `no mock for ${method} /${p.join("/")}`);
}

/* ---------- where agents run, spending limits, plan limits, Mac projects (2026-12-19) ---------- */

/** `&macoffline=1`: the Mac was last seen 3 h ago, so actions on its projects wait. */
const macOffline = params.get("macoffline") === "1";
/** `&sat=1` (local role mock): the Mac's own UI, with the link to the server; `&unreachable=1` breaks it. */
const isSat = !isServer && params.get("sat") === "1";
const movedHome = new Set<string>();
const uploadOn = new Set<string>(["acme-api", "x-mdm"]);
const satUnreachable = params.get("unreachable") === "1";

function whereOwn(): string | undefined {
  return isServer ? "VM" : isSat ? "Mac" : undefined;
}

/* spending limits: config defaults, one override set in the browser */
const DEFAULT_LIMITS: SpendingLimits = { daily_usd: 50, cap_usd: { s: 3, m: 8, l: 15 }, codex_runs_per_day: 6, monthly_usd: 300, project_daily_usd: 20, project_usd: {} };
let limits: SpendingLimits = clone(DEFAULT_LIMITS);
let limitsSource: SpendingView["source"] = isSat ? "server" : "config";
const monthSpent = 212.4;

function spendingView(): SpendingView {
  return {
    effective: limits,
    defaults: DEFAULT_LIMITS,
    source: limitsSource,
    editable: !isSat,
    readonly_reason: isSat ? "set on the server: the budget is one pool for the VM and this Mac" : "",
    ranges: { max_daily_usd: 1000, max_monthly_usd: 20000, max_codex_runs: 200, monthly_warn_pct: 80 },
    spend: { day_usd: spentToday, reserved_usd: 4.4, codex_runs: codexRuns, month_usd: monthSpent },
    month_missing: isServer && params.get("oldmac") === "1" ? ["Mac"] : [],
    time_zone: "UTC",
    projects: projects.slice(0, 6).map((pp, i) => ({ id: pp.id, name: pp.name, day_usd: round2(i * 3.1) })),
  };
}

function validateLimits(l: SpendingLimits): string | null {
  const num = (v: unknown) => typeof v === "number" && Number.isFinite(v);
  if (!num(l.daily_usd) || l.daily_usd < 0 || l.daily_usd > 1000) return "daily budget must be between $0 and $1000";
  for (const sz of ["s", "m", "l"] as const) {
    const c = l.cap_usd?.[sz];
    if (!num(c) || (c as number) <= 0) return `cap ${sz} must be above $0`;
    if ((c as number) > l.daily_usd) return `cap ${sz} $${(c as number).toFixed(2)} is above the daily budget $${l.daily_usd.toFixed(2)}`;
  }
  if (!Number.isInteger(l.codex_runs_per_day) || l.codex_runs_per_day < 0 || l.codex_runs_per_day > 200) return "codex runs per day must be between 0 and 200";
  if (!num(l.monthly_usd) || l.monthly_usd < 0 || l.monthly_usd > 20000) return "monthly budget must be between $0 and $20000";
  if (l.monthly_usd > 0 && l.monthly_usd < l.daily_usd) return "monthly budget must be 0 (none) or at least the daily budget";
  const pd = l.project_daily_usd ?? 0;
  if (!num(pd) || pd < 0 || pd > 1000) return "per project daily budget must be between $0 and $1000";
  return null;
}

/* plan limits: Claude from the Mac's status line, Codex from session logs on the Mac and the VM */
const inMin = (m: number) => new Date(LOADED + m * MIN).toISOString();
function planLimits(): PlanLimitsResponse {
  const readings: PlanLimitsResponse["readings"] = [
    {
      tool: "claude",
      source: isServer ? "d-1" : "",
      limit_id: "claude",
      where: "Mac",
      via: "status_line",
      at: at(3 * MIN),
      windows: [
        { name: "five_hour", used_pct: 84, window_min: 300, resets_at: inMin(100), reset: false },
        { name: "weekly", used_pct: 41, window_min: 10080, resets_at: inMin(3 * 24 * 60), reset: false },
      ],
    },
    {
      tool: "codex",
      source: isServer ? "d-1" : "",
      limit_id: "codex",
      where: "Mac",
      via: "codex_log",
      at: at(9 * MIN),
      windows: [
        { name: "five_hour", used_pct: 14, window_min: 300, resets_at: inMin(220), reset: false },
        { name: "weekly", used_pct: 93, window_min: 10080, resets_at: inMin(30 * 60), reset: false },
      ],
    },
  ];
  if (isServer) {
    readings.push({
      tool: "codex",
      source: "",
      limit_id: "codex",
      where: "VM",
      via: "codex_log",
      at: at(2 * HOUR),
      windows: [
        { name: "five_hour", used_pct: 6, window_min: 300, resets_at: at(20 * MIN), reset: true },
        { name: "weekly", used_pct: 90, window_min: 10080, resets_at: inMin(30 * 60), reset: false },
      ],
    });
  }
  return {
    readings: readings.filter((r) => !clearedReadings.has(`${r.tool}/${r.source}/${r.limit_id}`)),
    waits: planWaits(),
    warn_pct: 80,
    block_pct: 90,
    notes: isServer ? ["VM Claude runs use claude -p, which has no status line: Claude readings come from the Mac."] : [],
  };
}

const clearedReadings = new Set<string>();

function planWaits(): PlanWait[] {
  if (clearedReadings.has(`codex/${isServer ? "d-1" : ""}/codex`)) return [];
  const until = inMin(30 * 60);
  const d = new Date(until);
  const when = `${d.toLocaleDateString("en-GB", { weekday: "short" })} ${d.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit" })}`;
  return [{ tool: "codex", window: "weekly", used_pct: 93, until, where: "Mac", text: `codex waits for the plan limit: weekly window at 93% until ${when}` }];
}

/* Mac projects as the server shows them (from what the Mac sent) */
const MAC_PID = "d-1.order-tracker";
const MAC_TOTALS_PID = "d-1.work-3";
const MAC_GARDEN_PID = "d-1.garden_planner";
const macCommands = new Map<string, MacCommand>();
let nextCmd = 1;

const MAC_ITEMS: BacklogItem[] = [
  { ...item(MAC_PID, "D-1", "Which carrier API first?", "needs_decision", { priority: "p2", notes: [{ key: "Context", text: "Two carriers send tracking webhooks." }, { key: "Options", text: "(a) DHL; (b) PPL" }, { key: "Recommendation", text: "(a), most parcels go by DHL." }] }), project: "order-tracker" },
  { ...item(MAC_PID, "T-1", "Parse DHL tracking webhook", "ready", { owner: "agent", size: "s", priority: "p2" }), project: "order-tracker" },
  { ...item(MAC_PID, "T-2", "CSV export of open orders", "in_review", { owner: "agent", size: "s" }), project: "order-tracker" },
  { ...item(MAC_PID, "T-3", "Retry failed webhooks", "in_progress", { owner: "agent", size: "m" }), project: "order-tracker" },
];

function macBacklog(): BacklogItem[] {
  if (!isServer) return [];
  return MAC_ITEMS.map((i) => {
    const c = macCommands.get(key(i.project_id, i.id));
    return c ? { ...i, where: "Mac", command: c } : { ...i, where: "Mac" };
  });
}

const MAC_REVIEW: ReviewDetail = {
  run: { ...mkRun(MAC_PID, "T-2", { id: "r-31", tool: "claude", model: "claude-sonnet-5-5", size: "s", branch: "", base_branch: "", state: "review", usd: 1.5, summary: "Added a CSV export of open orders.\nVerified: go test green." }, 70 * MIN, 50 * MIN), project: "order-tracker", cap_usd: 0, where: "Mac" },
  files: [
    { path: "export/csv.go", added: 40, deleted: 2 },
    { path: "export/csv_test.go", added: 31, deleted: 0 },
  ],
  diff: "",
  truncated: false,
  gates: "ok      go test\nok      gitleaks",
  diff_on_mac: true,
  where: "Mac",
};
reviewDetails.set(key(MAC_PID, "T-2"), MAC_REVIEW);
reviewTitles.set(key(MAC_PID, "T-2"), "CSV export of open orders");

function macSummaries(): Overview["projects"] {
  return [
    { id: MAC_PID, name: "order-tracker", profile: "private", stack: [], status: "working", current: { id: "T-3", title: "Retry failed webhooks", progress: 0.5 }, last_activity: iso(20 * MIN), tool: "claude", decisions: 1, agents: [], home: "mac", where: "Mac", online: !macOffline },
    { id: MAC_TOTALS_PID, name: "work-3", profile: "work", work: true, stack: [], status: "idle", current: null, last_activity: iso(HOUR), tool: null, decisions: 1, agents: [], home: "mac", where: "Mac", online: !macOffline, totals_only: true, totals: { day: new Date().toISOString().slice(0, 10), usd: 4.25, counts: { ready: 2, needs_decision: 1, done: 5 } } },
  ];
}

/**
 * Projects with no activity this week, only on the Projects view (T-25): Work and nested-folder
 * projects ("side-projects/timetable"). They are kept out of `projects` so the Network and Board
 * mocks other tests rely on stay as they are; overview().quiet counts them.
 */
interface ExtraProject {
  id: string;
  name: string;
  profile: Profile;
  lastMs: number;
  note: string | null;
  counts: Partial<Record<ItemStatus, number>>;
  week: number | null;
}
const EXTRA_PROJECTS: ExtraProject[] = [
  { id: "x-timetable", name: "side-projects/timetable", profile: "private", lastMs: 9 * DAY, note: "02_Projects/Timetable/Timetable.md", counts: { ready: 2, done: 6 }, week: 0.4 },
  { id: "x-village", name: "side-projects/hamlet-site", profile: "private", lastMs: 15 * DAY, note: null, counts: { done: 3 }, week: null },
  { id: "x-kit", name: "tools/baton-kit", profile: "private", lastMs: 11 * DAY, note: null, counts: {}, week: null },
  { id: "x-tracker", name: "mcp-servers/tracker-mcp-server", profile: "work", lastMs: 20 * DAY, note: null, counts: { ready: 3, in_progress: 1 }, week: null },
  { id: "x-mdm", name: "mcp-servers/mdm-mcp-server", profile: "work", lastMs: 8 * DAY, note: "02_Projects/MDM/MDM.md", counts: { done: 12 }, week: 2.15 },
  { id: "x-devpkg", name: "device_packages", profile: "work", lastMs: 30 * DAY, note: null, counts: { blocked: 1, done: 4 }, week: null },
];

function itemCounts(projectId: string): ProjectRow["counts"] {
  const out: ProjectRow["counts"] = {};
  for (const i of [...backlog, ...MAC_ITEMS]) if (i.project_id === projectId) out[i.status] = (out[i.status] ?? 0) + 1;
  return out;
}

/** GET /api/projects: every project, quiet or not (server role adds the Mac's, incl. a totals-only one). */
function projectRows(): ProjectRow[] {
  const rows: Omit<ProjectRow, "placement" | "home_actions">[] = projects.map((p) => ({
    id: p.id,
    name: p.name,
    profile: p.profile,
    workspace: p.profile === "private" ? "private" : "work",
    folder: "",
    ...(isServer ? { home: homeOf(p.id), ...(homeOf(p.id) === "mac" ? { where: "Mac", online: !macOffline } : {}) } : {}),
    totals_only: false,
    status: p.status,
    decisions: backlog.filter((i) => i.project_id === p.id && i.status === "needs_decision").length,
    counts: itemCounts(p.id),
    cost_week_usd: p.lastMs !== null && p.lastMs <= 7 * DAY ? round2(3 + (p.name.length % 7) * 4.1) : null,
    cost_day: null,
    last_activity: p.lastMs === null ? null : iso(p.lastMs),
    brain_note: p.note,
  }));
  for (const x of EXTRA_PROJECTS) {
    const home: Home = x.profile === "private" ? "server" : "mac";
    rows.push({
      id: x.id,
      name: x.name,
      profile: x.profile,
      workspace: x.profile === "private" ? "private" : "work",
      folder: x.name.includes("/") ? x.name.slice(0, x.name.indexOf("/")) : "",
      ...(isServer ? { home, ...(home === "mac" ? { where: "Mac", online: !macOffline } : {}) } : {}),
      totals_only: false,
      status: "idle",
      decisions: 0,
      counts: x.counts,
      cost_week_usd: x.week,
      cost_day: null,
      last_activity: iso(x.lastMs),
      brain_note: x.note,
    });
  }
  if (isServer) {
    // a private Mac project that only the Projects view lists (T-37 bulk move: its check fails on the Mac)
    rows.push({
      id: MAC_GARDEN_PID, name: "garden_planner", profile: "private", workspace: "private", folder: "", home: "mac", where: "Mac", online: !macOffline,
      totals_only: false, status: "idle", decisions: 0, counts: { ready: 1 }, cost_week_usd: null, cost_day: null, last_activity: iso(2 * DAY), brain_note: null,
    });
    for (const m of macSummaries()) {
      rows.push({
        id: m.id,
        name: m.name,
        profile: m.profile,
        workspace: m.profile === "private" ? "private" : "work",
        folder: "",
        home: "mac",
        where: "Mac",
        online: m.online,
        totals_only: m.totals_only === true,
        status: m.status,
        decisions: m.decisions,
        counts: m.totals ? m.totals.counts : itemCounts(m.id),
        cost_week_usd: null,
        cost_day: m.totals ? { day: m.totals.day, usd: m.totals.usd } : null,
        last_activity: m.last_activity,
        brain_note: null,
      });
    }
  }
  return rows
    .map(withPlacement)
    .map((r) => (isServer && r.home === "server" ? { ...r, dispatch_hold: dispatchHeld.has(r.id), agent_web: agentWeb.has(r.id) } : r))
    .map((r) => (breakerSkipped && r.id === "knowledge-base" ? { ...r, breaker: dispatchStatus().breaker?.skipped[0]?.text } : r));
}

/**
 * T-36: where a project lives and which switches the Mac's own UI offers for it. The server lists a
 * Mac project read-only (no actions), its own server-homed projects with the note that moves start on the Mac.
 */
function withPlacement(r: Omit<ProjectRow, "placement" | "home_actions">): ProjectRow {
  const moved = movedHome.has(r.id);
  const macSeenFromServer = isServer && r.where !== undefined;
  const work = r.profile === "work";
  const placement: ProjectRow["placement"] = !(isServer || isSat)
    ? "mac" // no server: nothing is copied anywhere
    : work
    ? r.totals_only || (!isServer && !uploadOn.has(r.id))
      ? "totals"
      : "details"
    : r.home === "server" || moved
      ? "server"
      : "mac";
  const out: ProjectRow = { ...r, placement, ...(isSat ? { home: moved ? "server" : "mac" } : {}) };
  if (isServer && macSeenFromServer && !moved) {
    // T-37: the server changes a Mac project's placement through commands the Mac applies
    const t = macTarget(r.id);
    const stopped = stoppedCopying.has(r.id);
    if (stopped) return { ...out, name: t!.name, placement: "totals", totals_only: true, home_actions: noActions };
    out.home_actions = {
      can_move: !work && t !== undefined && !t.totalsOnly,
      move_note: work ? "work projects stay on the Mac" : "",
      move_command: `baton home move ${r.name}`,
      work_profile: work,
      can_set_upload: work && !r.totals_only,
      upload: work && !r.totals_only,
    };
    return out;
  }
  if (isServer && macSeenFromServer && moved) {
    const moved2: ProjectRow = { ...out, home: "server", placement: "server", home_actions: { ...noActions, move_note: "home moves start on the Mac" } };
    delete moved2.where; // a server-homed project has no device
    delete moved2.online;
    return moved2;
  }
  if (macSeenFromServer || !(isServer || isSat)) return out;
  const reason = isServer ? "home moves start on the Mac" : moved ? "already homed on the server" : work ? "work projects stay on the Mac" : "";
  out.home_actions = {
    can_move: isSat && !work && !moved,
    move_note: reason,
    move_command: `baton home move ${r.name}`,
    work_profile: work,
    can_set_upload: work && !isServer,
    upload: uploadOn.has(r.id),
  };
  return out;
}

const noActions: NonNullable<ProjectRow["home_actions"]> = {
  can_move: false, move_note: "work projects stay on the Mac", move_command: "", work_profile: true, can_set_upload: false, upload: false,
};

function extraDetail(id: string): ProjectDetail | undefined {
  const x = EXTRA_PROJECTS.find((e) => e.id === id);
  if (!x) return undefined;
  const home: Home = isServer ? (x.profile === "private" ? "server" : "mac") : "local";
  return {
    project: {
      id: x.id,
      name: x.name,
      profile: x.profile,
      stack: [],
      status: "idle",
      current: null,
      last_activity: iso(x.lastMs),
      tool: null,
      decisions: 0,
      home,
      path: `~/${x.profile === "work" ? "code/work" : "code/private"}/${x.name}`,
      tracked: true,
    },
    brain: x.note ? { note: x.note, status_excerpt: "", updated: iso(DAY) } : null,
    policy: [],
    gate_runs: [],
    home,
  };
}

function queueMac(kind: string, pid: string, itemId: string): QueuedResponse {
  if (pid === MAC_TOTALS_PID) throw new MockError(409, "work-3 has uploads off: answer it on Mac");
  if (itemId && !MAC_ITEMS.some((i) => i.id === itemId)) throw new MockError(404, `order-tracker: no item ${itemId} reported by Mac`);
  const c: MacCommand = { id: `c-${nextCmd++}`, kind, item: itemId, state: "queued", result: "", created: iso(0), acked: null, waiting: macOffline };
  macCommands.set(key(pid, itemId), c);
  if (!macOffline) {
    // the Mac polls every few seconds and applies it
    setTimeout(() => {
      c.state = "applied";
      c.acked = new Date().toISOString();
      c.result = `${itemId} ${kind} applied`;
      invalidateMock();
    }, 2500);
  }
  return { ok: true, queued: true, command: c, message: macOffline ? "queued for Mac; Mac is offline, it runs when Mac is back" : "queued for Mac" };
}

function invalidateMock(): void {
  emit(pushEvent("backlog", MAC_PID, "Mac applied a command"));
}

function visibilityRoute(method: string, p: string[], b: Record<string, unknown>): unknown {
  const [, a, x, y, z] = p;
  if (a === "settings" && x === "spending") {
    if (method === "GET") return spendingView();
    if (isSat) throw new MockError(409, "spending limits are set on the server: the budget is one pool for the VM and this Mac");
    if (method === "DELETE") {
      limits = clone(DEFAULT_LIMITS);
      limitsSource = "config";
      return spendingView();
    }
    if (method === "PUT") {
      const l = b as unknown as SpendingLimits;
      const err = validateLimits(l);
      if (err) throw new MockError(400, err);
      limits = clone(l);
      limitsSource = "override";
      return spendingView();
    }
  }
  if (a === "plan-limits" && method === "GET") return planLimits();
  if (a === "plan-limits" && x === "clear" && method === "POST") {
    const k = `${String(b.tool)}/${String(b.source ?? "")}/${String(b.limit_id ?? "")}`;
    if (clearedReadings.has(k) || !planLimits().readings.some((r) => `${r.tool}/${r.source}/${r.limit_id}` === k))
      throw new MockError(404, "no such plan-limit reading");
    clearedReadings.add(k);
    return { ok: true };
  }
  if (!isServer) return undefined;
  if (a === "devices" && x === "d-1" && y === "dispatch" && method === "POST") return queueMac("dispatch", "d-1.", "");
  const mac = x === MAC_PID || x === MAC_TOTALS_PID;
  if (!mac) return undefined;
  if (method === "GET" && a === "projects" && !y) {
    const s = macSummaries().find((m) => m.id === x)!;
    const detail: ProjectDetail = {
      project: { ...s, path: "", tracked: true },
      home: "mac",
      where: "Mac",
      online: !macOffline,
      device: "d-1",
      upload: x === MAC_PID,
      runs: x === MAC_PID ? [MAC_REVIEW.run] : [],
      commands: [...macCommands.entries()].filter(([k]) => k.startsWith(`${x}/`)).map(([, c]) => c),
      brain: null,
      policy: [],
      gate_runs: x === MAC_PID ? [{ ts: iso(50 * MIN), result: "pass", duration_ms: 0, failed: [] }] : [],
    };
    return detail;
  }
  if (method === "GET" && a === "reviews") return undefined; // reviewDetails has the Mac run
  if (method !== "POST" || !x) return undefined;
  if (a === "decisions" && y) {
    if (!String(b.answer ?? "").trim()) throw new MockError(400, "answer is required");
    return queueMac("decide", x, y);
  }
  if (a === "items" && y && z === "move") return queueMac("move", x, y);
  if (a === "items" && y && z === "comments") return queueMac("comment", x, y);
  if (a === "runs" && y) return queueMac("run", x, y);
  if (a === "reviews" && y && z) return queueMac(z === "send-back" ? "send_back" : z, x, y);
  return undefined;
}
