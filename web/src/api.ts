// Typed client for the baton HTTP API (plan Task 12). The Go server owns the
// contract; every shape here is mirrored by internal/web/api_*.go.
//
// Conventions
// - Timestamps are RFC 3339 strings in UTC ("2026-12-18T14:03:00Z").
// - Dates (no time) are "YYYY-MM-DD".
// - Money is USD as a float (API-equivalent cost).
// - Rates are fractions 0..1.
// - Errors: non-2xx with body {"error": "..."}; 409 means a BACKLOG.md conflict, or for
//   /api/reviews/* a refused merge (dirty tree, wrong branch, merge conflict).
//
// Stage 2 contract choices (plan Task 6 leaves these open; Go must match):
// - Strings the server cannot fill are "" (item_id, project_id, reason, summary, gates,
//   obsidian_url, coverage note); timestamps that may be unknown are null.
// - Run.ended is null while running; Run.state is one of RunState.
// - ProjectCoverage keys: project_id, name, profile, note, note_updated, reads_7d,
//   writes_7d, last_commit, stale, suggestions.
// - ReviewDetail.gates is the gate report as plain text.
// - BrainEvent.tool is "baton" for origin "baton".
// - `brain` SSE frames carry text "<op> <target>" (see brainEventIsWrite).
// - SystemStatus.dispatch.notify is optional (config dispatch.notify); the UI shows
//   "set in config" when it is absent.
// - NeedsYou.waiting / reviews and Overview agents / center counts are stage-2 fields; the
//   UI tolerates their absence so it keeps working against a stage-1 server.
//
// Stage 3 (server role) contract choices; the Go side (internal/auth, connectors, gitsync,
// satellite) must match:
// - A local-role server has none of GET /auth/me, /api/connectors, /api/devices (404 or the SPA
//   shell); the UI then shows no login screen and no server sections. All new fields below are
//   optional for the same reason.
// - Login screen: shown when GET /auth/me returns {user: null} or any /api call returns 401.
// - POST /auth/passkey/begin {} -> {publicKey: {...}} (go-webauthn CredentialAssertion, binary
//   fields base64url). The server keeps the challenge in a short-lived cookie; the UI sends
//   POST /auth/passkey/finish with the standard WebAuthn JSON of the assertion
//   ({id, rawId, type, response:{authenticatorData, clientDataJSON, signature, userHandle}}).
// - POST /auth/passkey/register/begin {name} -> {publicKey: {...}} (CredentialCreation);
//   POST /auth/passkey/register/finish with the attestation JSON
//   ({id, rawId, type, response:{attestationObject, clientDataJSON}, transports}).
// - POST /auth/totp {code} and POST /auth/recovery {code}: 200 {ok:true} and the session cookie,
//   401 {error} for a wrong code, 429 {error} (+ Retry-After seconds) while locked out.
// - POST /auth/recovery/regenerate {} -> {codes: string[]}, shown once.
// - POST /auth/logout and /auth/logout-all -> {ok:true}.
// - POST /api/connectors/{name}/test and POST /api/devices/{id}/revoke -> 200 {ok:true}
//   (or the updated object); the UI refetches the list afterwards.

import type { Route } from "./lib";
import { mockEvents, mockFetch, mockEnabled } from "./mock";

/* ---------- shared enums ---------- */

export type Profile = string;
export type Tool = "claude" | "codex";
export type ProjectStatus = "working" | "review" | "idle";
export type Priority = "p1" | "p2" | "p3";
/** "agent" or the human owner's handle (any other @handle is a person). */
export type Owner = string;
export type Size = "s" | "m" | "l";
export type ItemKind = "decision" | "task";
/** Backlog sections in file order. */
export type ItemStatus = "needs_decision" | "ready" | "in_progress" | "in_review" | "blocked" | "done";

export const STATUSES: readonly ItemStatus[] = [
  "needs_decision",
  "ready",
  "in_progress",
  "in_review",
  "blocked",
  "done",
] as const;

export const STATUS_LABEL: Record<ItemStatus, string> = {
  needs_decision: "Needs decision",
  ready: "Ready",
  in_progress: "In progress",
  in_review: "In review",
  blocked: "Blocked",
  done: "Done",
};

/* ---------- GET /api/overview ---------- */

export interface Pulse {
  done_week: number;
  done_prev: number;
  cost_week: number;
  cost_prev: number;
  /** null when nothing was done this week */
  cost_per_done: number | null;
  /** 0..1, null when no gate ran this week */
  gate_pass_rate: number | null;
}

export interface Center {
  done_today: number;
  live_sessions: number;
  decisions_waiting: number;
  /** stage 2: sessions in `waiting` for less than 30 min */
  waiting_for_you: number;
  /** stage 2: sessions in `approval` */
  approvals: number;
}

export interface CurrentItem {
  id: string;
  title: string;
  /** 0..1 */
  progress: number;
}

/** Where a project lives (stage 3): this machine (local role), the VM, or the Mac. */
export type Home = "local" | "server" | "mac";

export interface ProjectSummary {
  id: string;
  name: string;
  profile: Profile;
  stack: string[];
  status: ProjectStatus;
  current: CurrentItem | null;
  last_activity: string | null;
  tool: Tool | null;
  /** open decisions in this project */
  decisions: number;
  /** stage 2: live (not ended) agent sessions in this project, same order as GET /api/agents */
  agents: ProjectAgent[];
  /** stage 3; absent on a stage-2 server */
  home?: Home;
  /** server role, satellite projects: the device name ("Mac") */
  where?: string;
  /** true for a project in the work profile */
  work?: boolean;
  /** a work project of the Mac with uploads off: only name, counts and cost are known */
  totals_only?: boolean;
  /** satellite projects: whether the device was seen within 2 minutes */
  online?: boolean;
  /** satellite work projects: the newest day's totals, counts by status word */
  totals?: { day: string; usd: number; counts: Partial<Record<ItemStatus, number>> };
}

/**
 * Server role: the newest command the owner queued for a satellite's item. `waiting` is true while it is
 * queued and the device is offline (it is applied when the device is back).
 */
export interface MacCommand {
  id: string;
  kind: string;
  item?: string;
  state: "queued" | "applied" | "failed";
  result: string;
  created: string;
  acked: string | null;
  waiting: boolean;
  /** a placement command the Mac took and has not answered (a move can run for a long time) */
  running?: boolean;
  /** home_preview: the Mac's preview once it answered (the list carries only the one-line `result`) */
  preview?: HomePreview;
  /** home_move: what the Mac did */
  move?: { key: string; server_project_id: string; message: string; warnings: string[] };
}

/** Answer of an action on a satellite's project: it was queued, not done. */
export interface QueuedResponse extends OkResponse {
  queued?: boolean;
  command?: MacCommand;
  /** e.g. "queued for Mac; Mac is offline, it runs when Mac is back" */
  message?: string;
}

/** Agent avatar on a project card (GET /api/overview projects[].agents). */
export interface ProjectAgent {
  tool: Tool;
  state: AgentState;
  model: string;
}

export interface Overview {
  pulse: Pulse;
  center: Center;
  /** active projects only (activity in the last 7 days) */
  projects: ProjectSummary[];
  /** count of tracked projects with no activity in 7 days */
  quiet: number;
}

/* ---------- GET /api/projects (the Projects view: every project, quiet or not) ---------- */

/** workspace implied by the profile: work = ~/code/work, private = ~/code/private */
export type Workspace = "private" | "work";

export interface ProjectRow {
  id: string;
  /** path relative to the workspace root, e.g. "side-projects/timetable"; "work-3" for totals-only */
  name: string;
  profile: Profile;
  workspace: Workspace;
  /** first path segment of a name with a "/", else "" */
  folder: string;
  /** absent in the local role */
  home?: Home;
  /** satellite projects: the device name */
  where?: string;
  online?: boolean;
  /** a Work project of a satellite with uploads off: pseudonym, counts and cost only */
  totals_only: boolean;
  status: ProjectStatus;
  decisions: number;
  /** item counts by status; only statuses with items are present */
  counts: Partial<Record<ItemStatus, number>>;
  /** cost of the last 7 days; null when only a satellite's newest day is known (cost_day) */
  cost_week_usd: number | null;
  cost_day: { day: string; usd: number } | null;
  last_activity: string | null;
  /** vault-relative path of the linked brain note, null when unlinked or not known */
  brain_note: string | null;
  /** where the project's data lives (T-36) */
  placement: Placement;
  /**
   * server role, a project homed on the server: its agents are held (true) or allowed (false); absent
   * elsewhere. Allowing needs a session signed in with a passkey (T-43).
   */
  dispatch_hold?: boolean;
  /**
   * T-56: why the dispatcher skips this project for now ("circuit breaker: 3 failures in a row, skipped
   * until 14:05 (last: ...)"); absent when it does not.
   */
  breaker?: string;
  /**
   * T-56, server role, a project homed on the server: its unattended runs may use WebFetch and WebSearch
   * (default false). Allowing needs a session signed in with a passkey.
   */
  agent_web?: boolean;
  /**
   * the same switches as the project detail, for a project of this machine in the server and satellite
   * roles; absent where the Projects view can offer none (a Mac project listed by the server, the local role)
   */
  home_actions?: HomeActions;
}

/**
 * mac: a private project on the Mac only; server: homed on the server; details: a Work project that
 * stays on the Mac and copies its items, runs and gates; totals: a Work project that sends only totals.
 */
export type Placement = "mac" | "server" | "details" | "totals";

export interface ProjectListResponse {
  projects: ProjectRow[];
  /** T-38: this machine's projects a scan found that are not tracked */
  not_in_baton?: NotInBatonProject[];
  /** server role: what the Macs have not tracked is not known here */
  mac_unknown?: boolean;
}

export interface NotInBatonProject {
  id: string;
  name: string;
  workspace: Workspace;
  state: "untracked" | "ignored";
}

/* ---------- GET /api/needs-you ---------- */

export interface Decision {
  project_id: string;
  project: string;
  id: string;
  title: string;
  priority: Priority | null;
  age_days: number;
  context: string;
  /** option texts, e.g. "(a) macOS Keychain via go-keyring"; the text is the answer */
  options: string[];
  recommendation: string;
  /** unified diff for retro / AGENTS.md proposals */
  diff?: string;
  /** SHA-256 of the whole diff file; sent back with the answer so the apply refuses a changed diff */
  diff_sha256?: string;
  /** server role: the satellite's device name for a decision of a Mac project */
  where?: string;
  command?: MacCommand;
}

export interface AuditProposal {
  id: string;
  project_id: string;
  project: string;
  title: string;
  /** audit check that produced it, e.g. "gitleaks", "no-tests", "git-identity" */
  check: string;
  severity: "high" | "medium" | "low";
  detail: string;
  created: string;
}

export interface NewProject {
  id: string;
  name: string;
  path: string;
  profile: Profile;
  stack: string[];
  has_git: boolean;
  discovered: string;
}

/** A session that waits for you: `approval` first, then `waiting` < 30 min. */
export interface WaitingSession {
  tool: Tool;
  session: string;
  /** "" when the cwd did not resolve to a tracked project */
  project_id: string;
  project: string;
  state: AgentState;
  state_since: string;
  last_action: string;
}

/** GET /api/review-queue (T-73): a run in review with the AI review's state and staleness. */
export interface ReviewQueueItem {
  project_id: string;
  project: string;
  item_id: string;
  title: string;
  usd: number;
  summary: string;
  ended: string | null;
  age_days: number;
  /** approved = at the branch's current commit (Merge applies); outdated = the branch moved since */
  ai: "approved" | "changes" | "pending" | "outdated" | "not_reviewed" | "gate" | "too_big" | "denied" | "risky" | "review_failed" | "other";
  ai_detail?: string;
  findings: string[];
  /** the approved commit: what Merge sends back (only when ai is approved) */
  tip?: string;
  conflict: boolean;
  stale: boolean;
  stale_why?: string;
  /** where Merge lands the run */
  base_branch: string;
  /** why the run needs the owner's deliberate look: never in Merge all approved; a single Merge confirms the base */
  needs_look: string[];
  /** digest of needs_look: a single Merge sends it back; the server refuses when its fresh reasons differ */
  look_key?: string;
}

export interface ReviewQueue {
  items: ReviewQueueItem[];
  approved: number;
  stale_days: number;
  review_all: boolean;
}

export interface QueueMergeResult {
  project_id: string;
  item_id: string;
  ok: boolean;
  warning?: string;
  error?: string;
}

/** An In-review item with a baton branch, ready for Merge / Send back / Discard. */
export interface ReviewReady {
  project_id: string;
  project: string;
  item_id: string;
  title: string;
  usd: number;
  /** the agent's run summary; first line is the headline */
  summary: string;
  /** "VM" or the satellite's device name (server/satellite roles) */
  where?: string;
}

export interface NeedsYou {
  /** oldest first */
  decisions: Decision[];
  proposals: AuditProposal[];
  new_projects: NewProject[];
  /** stage 2 */
  waiting: WaitingSession[];
  /** stage 2 */
  reviews: ReviewReady[];
}

/* ---------- backlog ---------- */

export interface ItemNote {
  /** "Context", "Options", "Recommendation", "Decision", "Evidence", "Blocked", "Branch", ... */
  key: string;
  text: string;
}

export interface BacklogItem {
  project_id: string;
  project: string;
  id: string;
  kind: ItemKind;
  title: string;
  status: ItemStatus;
  priority: Priority | null;
  tags: string[];
  owner: Owner | null;
  size: Size | null;
  notes: ItemNote[];
  /** indented body lines that are not key: value notes, verbatim */
  body: string[];
  /** the owner's comments, oldest first; absent on an older server */
  comments?: ItemComment[];
  /** tasks the item names as prerequisites in its text ("After T-1", "Depends: T-1") */
  depends_on: string[];
  /** those of depends_on that are not Done yet: the item is not run while this is non-empty */
  waiting_for: string[];
  /** it waits, through other unfinished tasks, for itself: it never runs until the text is edited */
  waiting_cycle: boolean;
  /** server role, items of a satellite's project: device name and newest queued command */
  where?: string;
  command?: MacCommand;
}

/** A comment of the owner's; `at` is "YYYY-MM-DD HH:MM" in the server's time zone. */
export interface ItemComment {
  by: string;
  at: string;
  text: string;
}
/** characters in one comment (backlog.MaxComment) */
export const MAX_COMMENT = 2000;

export interface BacklogResponse {
  items: BacklogItem[];
}

export interface NewItemRequest {
  project: string;
  title: string;
  kind: "task";
  priority: Priority | null;
  tags: string[];
  owner: Owner | null;
  size: Size | null;
}

export interface ItemResponse {
  item: BacklogItem;
}

export interface MoveRequest {
  status: ItemStatus;
  note: string;
}

/* ---------- Ask: the one chat (server role) ---------- */

export interface AskTask {
  title: string;
  size: Size;
  /** plain text, lines separated by \n; render as text only */
  body: string;
  after_previous?: boolean;
}

export interface AskNewProject {
  name: string;
  summary: string;
  brain_folder?: string;
}

export interface AskProposal {
  reply: string;
  project_id?: string;
  new_project?: AskNewProject;
  tasks: AskTask[];
  start: boolean;
  confidence: number;
  alternatives?: string[];
  /** display name of project_id */
  project?: string;
  /** the owner named the project (prefix or picker) */
  fixed?: boolean;
  /** the project is homed on a satellite: tasks are queued for it, nothing starts from here */
  mac?: boolean;
  where?: string;
  /** vault notes the proposal was grounded in */
  sources?: string[];
  source: "model" | "rules";
  note?: string;
  /** a read-only investigation run the model proposes (T-67) */
  investigate?: AskInvestigation;
}

export interface AskInvestigation {
  project_id: string;
  /** the owner's question as the agent gets it; render as text only */
  question: string;
  project?: string;
  mac?: boolean;
  /** the owner's message the question was written from (Baton sets it, not the model) */
  asked?: string;
}

export interface AskItemRef {
  project_id: string;
  project: string;
  id?: string;
  title: string;
  command?: string;
}

export interface AskResult {
  message: string;
  items?: AskItemRef[];
  run_id?: string;
  created?: { project_id: string; name: string; repo: string; path: string; note?: string; note_skipped?: string };
  warnings?: string[];
}

export type AskState = "" | "proposed" | "applying" | "filed" | "started" | "dismissed";

export interface AskMessage {
  id: number;
  thread: string;
  role: "user" | "assistant";
  text: string;
  proposal?: AskProposal;
  state?: AskState;
  result?: AskResult;
  /** "investigation": the answer of an investigation run */
  source?: "model" | "rules" | "investigation";
  cost_usd?: number;
  created: string;
}

export interface AskProjectOption {
  id: string;
  name: string;
  /** "VM" or the satellite's name */
  where?: string;
  mac?: boolean;
}

export interface AskThread {
  thread: string;
  messages: AskMessage[];
  projects: AskProjectOption[];
  can_create: boolean;
  can_run: boolean;
  /** investigations are wired here (T-67); investigate_usd is one run's cap */
  can_investigate?: boolean;
  investigate_usd?: number;
  /** ids of the investigation runs still running (the page waits only for those) */
  investigations_running?: string[];
  spent_usd: number;
  daily_usd: number;
  per_message_usd: number;
  model: string;
  /** models one message may ask for; absent on an older server */
  models?: string[];
}

/** a past conversation of the browser chat */
export interface AskThreadInfo {
  id: string;
  title: string;
  messages: number;
  updated: string;
  current: boolean;
}

export type AskAction = "file" | "file_run" | "create" | "dismiss" | "investigate";

export interface AskChoice {
  action: AskAction;
  project_id?: string;
  titles?: string[];
  name?: string;
}

export interface OkResponse {
  ok: boolean;
  /** the write happened, but a follow-up (e.g. the brain entry) failed */
  warning?: string;
}

/* ---------- GET /api/projects/{id} ---------- */

export interface GatePolicy {
  check: string;
  /** false = warn only */
  blocking: boolean;
  /** fixed blocking checks (gitleaks, tls-disable) cannot be switched */
  locked: boolean;
}

export interface GateRun {
  ts: string;
  result: "pass" | "fail" | "warn";
  duration_ms: number;
  failed: string[];
}

/** Git sync state of a server-homed project (stage 3). */
export interface SyncStatus {
  ahead: number;
  behind: number;
  paused: boolean;
  /** why sync is paused, "" otherwise */
  reason: string;
  /** last successful sync; null when it never ran */
  at: string | null;
}

export interface ProjectDetail {
  /** stage 2 adds no agents here; they are on GET /api/overview and /api/agents */
  project: Omit<ProjectSummary, "agents"> & { path: string; tracked: boolean };
  /** stage 3 (top level of the response; the UI also reads project.home as a fallback) */
  home?: Home;
  /** stage 3: work project content is uploaded to the server (project_home.upload) */
  upload?: boolean;
  /** stage 3: null when the project is not server-homed */
  sync?: SyncStatus | null;
  /** server-homed projects: the Forgejo repo, `<owner>/<name>` (an adopted repo keeps its own org) */
  repo?: string;
  /** server-homed projects: the branch the server works on (main unless an adopted repo's default branch is another) */
  base_branch?: string;
  /**
   * stage 3, server role, server-homed projects only: the dispatcher starts none of its agents on its own
   * until you allow them (a moved project starts held). A run you start by hand still runs.
   */
  dispatch_hold?: boolean;
  /** server and satellite roles: which home buttons to show */
  home_actions?: HomeActions;
  /** server role, satellite projects: device name, online state, device id, runs and queued commands */
  where?: string;
  online?: boolean;
  device?: string;
  runs?: Run[];
  commands?: MacCommand[];
  brain: { note: string; status_excerpt: string; updated: string | null } | null;
  policy: GatePolicy[];
  gate_runs: GateRun[];
}

export interface HomeActions {
  /** the Move button is offered (satellite role, not on the server yet, not a work project) */
  can_move: boolean;
  /** why the move is not offered here; "" when it is */
  move_note: string;
  move_command: string;
  work_profile: boolean;
  /** the upload switch is shown (work project, not the server) */
  can_set_upload: boolean;
  upload: boolean;
}

export interface HomePreview {
  project: string;
  path: string;
  remote: string;
  branches: string[];
  skipped: string[];
  refusals: string[];
  can_move: boolean;
  command: string;
  /**
   * the project's own remote names an existing repo in an org the server adopts from: the move homes the
   * project on it (`target`, taken from the remote `adopt_from`) and creates nothing
   */
  adopt: boolean;
  /** `<owner>/<repo>` the move uses; "" when the server was not asked (a new repo named after the project) */
  target: string;
  adopt_from: string;
  /** adopt only: a new repo of the server's own org is the other choice (`create: true`) */
  can_create: boolean;
  /** sent back with the move: the server refuses (409, new preview) when the project changed since */
  digest: string;
}

/* ---------- cost ---------- */

export type CostBy = "project" | "model" | "tool";

export interface CostRow {
  key: string;
  input: number;
  output: number;
  cache_write: number;
  cache_read: number;
  usd: number;
  /** messages without a known price (counted, not costed) */
  unpriced: number;
  sessions: number;
  /** split by model family ("opus" | "sonnet" | "haiku" | "gpt" | other), only when by=project */
  families?: { family: string; usd: number }[];
}

export interface CostReport {
  since: string;
  by: CostBy;
  total_usd: number;
  rows: CostRow[];
}

export interface TopSession {
  id: string;
  project_id: string;
  project: string;
  tool: Tool;
  model: string;
  started: string;
  duration_min: number;
  usd: number;
  input: number;
  output: number;
  cache_read: number;
  cache_write: number;
  avg_context: number;
  max_context: number;
  /** parsed causes, e.g. "large context reread 14x", "opus for a small edit" */
  causes: string[];
  /** server/satellite roles: "VM", "this machine" or the satellite's device name */
  where?: string;
}

export interface TopSessionsResponse {
  sessions: TopSession[];
}

/* ---------- run history (GET /api/runs) ---------- */

export interface HistoryRun {
  /** "" = this machine, else the satellite's name */
  device: string;
  id: string;
  project_id: string;
  project: string;
  item_id: string;
  tool: string;
  model: string;
  size: string;
  branch: string;
  state: string;
  /** "passed", "failed" or "" (the gates did not run) */
  gates: string;
  reason: string;
  summary: string;
  started: string;
  ended: string | null;
  usd: number;
  /** the item's title and the board's project id; absent when the item is no longer in the backlog */
  title?: string;
  board_project?: string;
}

/** T-84: one readable entry of a run's log (GET /api/runs/{run}/log). Text only, never HTML. */
export interface RunLogLine {
  kind: "text" | "tool" | "error" | "done" | "plain";
  text: string;
}

export interface RunLogResponse {
  run_id: string;
  item_id: string;
  state: string;
  /** the log may still grow: ask again from `next` */
  running: boolean;
  /** there is more to read right now */
  more: boolean;
  /** the log starts before these lines */
  earlier: boolean;
  /** no log yet, or it was removed */
  missing: boolean;
  next: number;
  size: number;
  lines: RunLogLine[];
}

/** A satellite project that sends totals only (work profile, uploads off), per day. */
export interface HistoryTotal {
  device: string;
  project: string;
  day: string;
  usd: number;
  runs: number;
  run_usd: number;
}

export interface RunHistoryResponse {
  since: string;
  runs: HistoryRun[];
  totals: HistoryTotal[];
}

/* ---------- how well agents do (GET /api/metrics) ---------- */

/** Task runs of a project, an engine or all; null = nothing to compute it from. */
export interface MetricsGroup {
  key: string;
  name: string;
  /** task runs: an item's run with Baton's own retries and fix run counted as one */
  runs: number;
  open: number;
  in_review: number;
  merged: number;
  sent_back: number;
  discarded: number;
  failed: number;
  /** stopped by the owner, not decided */
  stopped: number;
  /** the work was on the base branch already, not decided */
  already_done: number;
  /** merged + sent back + discarded + failed */
  decided: number;
  /** merged / decided; null under min_decided */
  success_rate: number | null;
  median_sec: number | null;
  avg_usd: number | null;
  usd: number;
  /** everything spent / merged */
  usd_per_merged: number | null;
}

export interface MetricsReport {
  days: number;
  from: string;
  min_decided: number;
  /** more runs than one read takes: the oldest are missing */
  truncated: boolean;
  totals: MetricsGroup;
  projects: MetricsGroup[];
  engines: MetricsGroup[];
  weeks: { start: string; runs: number; merged: number; usd: number }[];
  /** routine, review and investigation runs */
  other: { runs: number; usd: number };
  /** this Baton runs the agents' network allowlist */
  egress_on: boolean;
  /** the days denied_hosts can cover: fewer than days when events are kept shorter */
  denied_days: number;
  /** a host is noted at most once an hour, so times is not single connections */
  denied_hosts: { host: string; times: number; last: string }[];
}

/* ---------- timeline ---------- */

export interface TimelineEntry {
  project_id: string;
  project: string;
  id: string;
  kind: ItemKind;
  title: string;
}

export interface TimelineDay {
  date: string;
  done: number;
  decisions: number;
  usd: number;
  items: TimelineEntry[];
  /** server/satellite roles: agent runs started that day and where they ran */
  runs?: TimelineRun[];
}

export interface TimelineRun {
  project_id: string;
  project: string;
  item_id: string;
  tool: Tool;
  state: RunState;
  usd: number;
  where: string;
}

export interface TimelineResponse {
  /** oldest first */
  days: TimelineDay[];
}

/* ---------- activity / SSE ---------- */

export type ActivityKind =
  | "session_start"
  | "session_end"
  | "item_moved"
  | "item_added"
  | "item_comment"
  | "gate_pass"
  | "gate_fail"
  | "decision_answered"
  | "decision_proposed"
  | "backlog"
  | "brain"
  | "retro"
  | "agent_state"
  | "run_started"
  | "run_review"
  | "run_failed"
  | "merged";

export const ACTIVITY_KINDS: readonly ActivityKind[] = [
  "session_start",
  "session_end",
  "item_moved",
  "item_added",
  "item_comment",
  "gate_pass",
  "gate_fail",
  "decision_answered",
  "decision_proposed",
  "backlog",
  "brain",
  "retro",
  "agent_state",
  "run_started",
  "run_review",
  "run_failed",
  "merged",
] as const;

export interface ActivityEvent {
  id: number;
  ts: string;
  kind: ActivityKind;
  project_id: string;
  project: string;
  text: string;
}

export interface ActivityResponse {
  /** newest first */
  events: ActivityEvent[];
}

/* ---------- knowledge ---------- */

export interface KnowledgeProject {
  id: string;
  name: string;
  profile: Profile;
  /** vault-relative path of the linked note, null when unlinked */
  brain_note: string | null;
  status_excerpt: string;
  updated: string | null;
  /** candidate note paths when unlinked */
  suggestions: string[];
}

export interface KnowledgeResponse {
  /** every tracked project */
  projects: KnowledgeProject[];
}

/* ---------- stage 2: agents (GET /api/agents) ---------- */

/**
 * Live state of one Claude Code / Codex session. `idle` = waiting for more than 30 min,
 * `ended` = SessionEnd or no activity for 2 h (both derived by the server).
 */
export type AgentState = "working" | "waiting" | "approval" | "idle" | "ended";

/** Stage 3: where a session runs. `dispatch` is a run started by the dispatcher. */
export type AgentSource = "vm" | "mac" | "dispatch";

export interface AgentSession {
  tool: Tool;
  session: string;
  /** "" when the cwd did not resolve to a tracked project */
  project_id: string;
  project: string;
  /** "" when no backlog item is known for the session */
  item_id: string;
  model: string;
  state: AgentState;
  state_since: string;
  /** tool + short argument, at most 120 chars, e.g. "Edit server.go"; "" before the first tool call */
  last_action: string;
  last_seen: string;
  /** "owner" or "dispatch:<run id>" (older rows may hold another name) */
  origin: string;
  usd: number;
  /** stage 3; absent on a local-role server */
  source?: AgentSource;
  /** server/satellite roles: "VM", "this machine" or the satellite's device name ("Mac") */
  where?: string;
}

export interface AgentsResponse {
  /** approval, waiting, working, idle, ended; newest first within a state */
  sessions: AgentSession[];
}

/* ---------- stage 2: system health (GET /api/system) ---------- */

export interface SystemStatus {
  serve: { started: string; version: string };
  scan: { last: string | null };
  ingest: { last: string | null; ok: boolean };
  hooks: { installed: boolean; last_event: string | null };
  /** last / last_ok from <DataDir>/weekly.log; null when the weekly review never ran */
  weekly: { next: string | null; last: string | null; last_ok: boolean | null };
  dispatch: {
    enabled: boolean;
    paused: boolean;
    /** why nothing starts, e.g. "budget reached", "paused"; "" when runs may start */
    reason: string;
    /** config `dispatch.notify`; optional, not in the Task 6 block (see note below) */
    notify?: boolean;
  };
  /** stage 3, server role only; the UI shows the server health items when `server` is present */
  server?: { role: string; public_host: string };
  forgejo?: { last_sync: string | null; ok: boolean };
  syncthing?: { state: string; last: string | null };
  satellites?: { name: string; last_seen: string | null }[];
  /** present only while a problem is open (a failed unit, a full disk, an old backup): `baton alert` and `baton health` */
  alerts?: { name: string; message: string; since: string }[];
  /** server/satellite roles: what this instance is called in "where" badges ("VM", "Mac") */
  where?: string;
  /** server/satellite roles: the links to satellites, the agent runner and the server */
  links?: Links;
  /** the @handle Baton writes for human-owned items (default "owner") */
  owner_handle?: string;
  /** Obsidian vault name used in obsidian:// links */
  vault_name?: string;
  /** name of the work profile (default "work") */
  work_profile?: string;
}

export type RunnerState = "on" | "off" | "unreachable";

export interface SatelliteLink {
  id: string;
  name: string;
  /** seen within the last 2 minutes */
  online: boolean;
  last_seen: string | null;
}

export interface Links {
  /** server role */
  satellites?: SatelliteLink[];
  /** server role: the VM agent runner (baton runner socket) */
  runner?: { state: RunnerState; detail: string };
  /** satellite role: the link to the server */
  server?: { state: "connected" | "unreachable" | "unknown"; last_ok: string | null; last_fail: string | null; error: string };
}

/* ---------- stage 2: dispatcher (GET /api/dispatch, POST /api/runs/{project}/{id}) ---------- */

/**
 * Run lifecycle: running -> review (gates passed, item In review) or failed (item Blocked);
 * review -> merged | discarded (the owner's click). Unknown values render as plain text.
 */
export type RunState = "running" | "review" | "failed" | "merged" | "discarded";

export interface Run {
  id: string;
  project_id: string;
  project: string;
  item_id: string;
  tool: Tool;
  model: string;
  size: Size;
  /** baton/<ID>-<slug> */
  branch: string;
  base_branch: string;
  state: RunState;
  started: string;
  /** null while running */
  ended: string | null;
  /** cost so far (Claude: total_cost_usd; Codex: 0) */
  usd: number;
  cap_usd: number;
  /** failure reason; "" otherwise */
  reason: string;
  /** agent's closing summary; "" while running */
  summary: string;
  /** server/satellite roles: "VM" or the device name */
  where?: string;
  /** this run retries that run (automatically after a transient failure, or by Retry) */
  retry_of?: string;
  /** this machine's runs: the run that retried this one */
  retried_as?: string;
  /** provider profile of a Claude run ("deepseek", "openrouter"); "" = none */
  profile?: string;
  /** routing note: which choice ran and what was skipped ("" = no routing) */
  route?: string;
}

export interface QueuedItem {
  project_id: string;
  project: string;
  item_id: string;
  title: string;
  size: Size;
  model: string;
  tool: Tool;
}

export interface DispatchStatus {
  enabled: boolean;
  paused: boolean;
  /** "" when runs may start */
  reason: string;
  spent_usd: number;
  budget_usd: number;
  codex_runs: number;
  codex_limit: number;
  running: Run[];
  /** next eligible items, in start order */
  queue: QueuedItem[];
  /** monthly agent budget; 0 = none */
  month_spent_usd?: number;
  month_budget_usd?: number;
  /** pooled budget reserved by running runs (all devices) */
  reserved_usd?: number;
  /** tools held back by a plan limit window at 90 % or more */
  plan_waits?: PlanWait[];
  /** T-56: a deploy drains the runs: nothing new starts (the owner's Run says so too) */
  draining?: boolean;
  /** T-56: the failure circuit breaker */
  breaker?: BreakerStatus;
  /** T-56: "" when spend could be read; else why no run starts (the budget fails closed) */
  budget_error?: string;
  /** T-56: the agents' network proxy (server role); denied = requests refused since the start */
  egress?: { enabled: boolean; allowed?: number; denied?: number; top_denied?: string[] };
}

export interface BreakerStatus {
  /** infrastructure failures stopped every automatic start */
  tripped: boolean;
  reason: string;
  since?: string;
  next_probe?: string;
  /** projects skipped after 3 failures in a row */
  skipped: { project_id: string; project: string; until: string; failures: number; last: string; text: string }[];
  /** items put back to Ready after an infrastructure failure, waiting for their retry time */
  waiting: number;
}

export interface PlanWait {
  tool: Tool;
  window: string;
  used_pct: number;
  until: string;
  where: string;
  /** e.g. "claude waits for the plan limit: 5-hour window at 93% until Mon 15:04" */
  text: string;
}

/* ---------- spending limits (GET/PUT/DELETE /api/settings/spending) ---------- */

export interface SpendingLimits {
  daily_usd: number;
  cap_usd: Record<Size, number>;
  codex_runs_per_day: number;
  /** 0 = no monthly budget (default $300) */
  monthly_usd: number;
  /** T-56: one project's daily budget (0 = none, default $20); project_usd overrides it per project id */
  project_daily_usd?: number;
  project_usd?: Record<string, number>;
}

export interface SpendingView {
  effective: SpendingLimits;
  defaults: SpendingLimits;
  /** config (defaults), override (set in the browser), server (a satellite follows the server) */
  source: "config" | "override" | "server";
  editable: boolean;
  /** why the form is read-only, "" otherwise */
  readonly_reason: string;
  ranges: { max_daily_usd: number; max_monthly_usd: number; max_codex_runs: number; monthly_warn_pct: number };
  spend: { day_usd: number; reserved_usd: number; codex_runs: number; month_usd: number };
  /** satellites (by name) that report no month spend: an older build, counted as $0 this month */
  month_missing?: string[];
  /** IANA zone days and months are counted in (the server's, on both sides) */
  time_zone?: string;
  /** T-56: the projects a daily budget can be set for, with today's spend */
  projects?: { id: string; name: string; day_usd: number }[];
}

/* ---------- plan limits (GET /api/plan-limits) ---------- */

export interface PlanWindow {
  /** five_hour, weekly or another window name */
  name: string;
  used_pct: number;
  window_min: number;
  resets_at: string | null;
  /** true once resets_at has passed: the reading is stale */
  reset: boolean;
}

export interface PlanReading {
  tool: Tool;
  /** identifies the reading for Clear: "" this machine, a device id, or "server" */
  source: string;
  limit_id: string;
  /** "VM", "this machine" or the device name */
  where: string;
  /** status_line or codex_log */
  via: string;
  at: string;
  windows: PlanWindow[];
}

export interface PlanLimitsResponse {
  readings: PlanReading[];
  waits: PlanWait[];
  warn_pct: number;
  block_pct: number;
  /** what is not connected, e.g. VM Claude runs have no status line */
  notes: string[];
}

export interface RunResponse {
  run: Run;
}

/* ---------- stage 2: review (GET /api/reviews/{project}/{id}) ---------- */

export interface FileStat {
  path: string;
  added: number;
  deleted: number;
}

export interface ReviewDetail {
  run: Run;
  files: FileStat[];
  /** unified diff base...branch, capped by the server (default 400 KB) */
  diff: string;
  /** true when `diff` was cut at the cap */
  truncated: boolean;
  /** gate report of the run as plain text (one line per check); "" when none was recorded */
  gates: string;
  /** server role, a satellite's run: only metadata came; the diff stays on the device */
  diff_on_mac?: boolean;
  where?: string;
  command?: MacCommand | null;
  /** T-51, server role: what the autopilot's review agent decided about this run, if it looked at it */
  autopilot?: AutopilotReviewLine | null;
  /** T-69: the run was gated before Baton recorded the gated commit; Merge needs the owner to confirm this commit */
  ungated_tip?: string;
}

/** The autopilot's outcome for one run: why it merged, or why it left the run for the owner. */
export type AutopilotOutcome =
  | "merged"
  | "gate"
  | "risky"
  | "denied"
  | "too_big"
  | "capped"
  | "not_approved"
  | "review_failed"
  | "waiting"
  | "merge_failed"
  | "needs_confirmation";

/* ---------- stage 2: brain (GET /api/brain) ---------- */

export type BrainOp = "context" | "search" | "read" | "write" | "log" | "review";

export interface VaultHealth {
  notes: number;
  /** .md count per top-level folder, e.g. {"02_Projects": 96} */
  folders: Record<string, number>;
  /** lines starting "- " in today's 08_Log file */
  today_log: number;
  inbox: number;
  /** vault-relative paths of iCloud conflict copies; any entry blocks brain writes */
  conflicts: string[];
}

export interface ProjectCoverage {
  project_id: string;
  name: string;
  profile: Profile;
  /** vault-relative note path; "" when the project has no linked note */
  note: string;
  note_updated: string | null;
  reads_7d: number;
  writes_7d: number;
  last_commit: string | null;
  /** note older than 10 commits / 30 days while the project changed */
  stale: boolean;
  /** candidate note paths when unlinked */
  suggestions: string[];
}

export interface BrainUsage {
  sessions: number;
  /** sessions that called brain_context */
  with_context: number;
  /** sessions that wrote to the brain */
  with_write: number;
  /** sessions that edited code but wrote nothing to the brain */
  code_sessions_no_write: number;
  top_notes: { note: string; reads: number }[];
}

export interface BrainEvent {
  ts: string;
  /** "claude" | "codex" for sessions, "baton" for Baton's own vault writes */
  tool: string;
  /** "" for origin baton */
  session: string;
  project_id: string;
  project: string;
  op: BrainOp;
  /** note path (read/write/review) or search scope; never query text or note content */
  target: string;
  origin: "session" | "baton";
  /** obsidian://open?vault=<vault>&file=...; "" when target is not a note */
  obsidian_url: string;
}

export interface BrainResponse {
  health: VaultHealth;
  coverage: ProjectCoverage[];
  usage: BrainUsage;
  /** newest first */
  feed: BrainEvent[];
}

/* ---------- knowledge map (GET /api/brain/graph, GET /api/brain/note) ---------- */

export interface GraphNode {
  /** vault-relative, with ".md" */
  path: string;
  /** the file name without ".md" */
  title: string;
  /** top-level folder, "" for a note in the vault root */
  folder: string;
  links_out: number;
  links_in: number;
  /** the project whose brain note this is */
  project_id: string | null;
  project_name: string | null;
  updated: string;
}

export interface GraphFolder {
  name: string;
  notes: number;
}

export interface BrainGraph {
  nodes: GraphNode[];
  /** [from, to] indexes into nodes */
  edges: [number, number][];
  /** the folders of the returned nodes */
  folders: GraphFolder[];
  /** notes in the vault (09_Archive only with archive); more than nodes.length when capped */
  total_nodes: number;
  capped: boolean;
  limit: number;
  /** notes left out because their content is not on this computer (iCloud evicted them) */
  not_downloaded: number;
  archive: boolean;
  built: string;
}

export interface BrainNote {
  path: string;
  title: string;
  /** at most 600 characters of "## Status", or of the body when the note has none */
  excerpt: string;
  from_status: boolean;
}

/**
 * Same format as the server's obsidian_url (used for coverage notes, which carry no URL):
 * the given vault name, vault-relative path without ".md", URL-encoded. An empty vault name
 * leaves the vault parameter out, so Obsidian opens the note in the last used vault.
 */
export function obsidianUrl(vault: string, notePath: string): string {
  const v = vault ? `vault=${encodeURIComponent(vault)}&` : "";
  return `obsidian://open?${v}file=${encodeURIComponent(notePath.replace(/\.md$/i, ""))}`;
}

/**
 * `brain` SSE frames are plain ActivityEvents (the events table has no op column). Contract
 * choice: the server writes `text` as "<op> <target>", e.g. "read 02_Projects/Baton/Baton.md".
 * Write-like ops pulse the Network wires brightly, everything else thinly.
 */
export function brainEventIsWrite(text: string): boolean {
  return /^(write|log|review|remember|append|create|update)/i.test(text.trim()) || /\b(written|wrote|updated|appended)\b/i.test(text);
}

/* ---------- stage 3: auth (server role) ---------- */

export interface PasskeyInfo {
  id: string;
  name: string;
  created: string;
  last_used: string | null;
}

/** GET /auth/me. `user` is null while signed out. */
export interface AuthMe {
  role: string;
  /** T-54: "access" (Cloudflare Access in front) or "passkey" (Baton's own login, no Access) */
  identity: "access" | "passkey";
  user: { email: string } | null;
  passkeys: PasskeyInfo[];
  totp: boolean;
  /** false in passkey mode: an authenticator code does not sign in without Access */
  totp_login: boolean;
  recovery_left: number;
}

/** go-webauthn wraps the options in `publicKey`; binary fields are base64url strings. */
export interface WebAuthnOptionsJSON {
  publicKey: Record<string, unknown>;
}

/** The standard WebAuthn JSON of an assertion or an attestation (see webauthn.ts). */
export type WebAuthnCredentialJSON = Record<string, unknown>;

/* ---------- stage 3: connectors and devices ---------- */

export type ConnectorState = "ok" | "failing" | "unset";

export interface Connector {
  /** "forgejo", "telegram", "satellite:macbook" */
  name: string;
  kind: string;
  /** non-secret settings only */
  config: Record<string, string>;
  secret_set: boolean;
  status: ConnectorState;
  checked_at: string | null;
  /** result of the last check; never contains a secret */
  detail: string;
  /** e.g. "baton connector set forgejo"; "" when the connector has no secret */
  set_command: string;
  /** true: the card offers a write-only paste field (the value is never sent back) */
  secret_input?: boolean;
  /** settings the card may edit; pinned ones are set in the server's config.toml */
  config_keys?: string[];
  pinned?: string[];
  /** what it is for and how to get its key; any registered kind has one */
  guide?: ConnectorGuide | null;
}

export interface ConnectorGuide {
  title: string;
  /** engine, git, brain, notify, network, access, device, backup, other */
  category: string;
  purpose: string;
  steps?: string[];
  links?: { label: string; url: string }[];
  scopes?: string[];
  secret_label?: string;
  secret_hint?: string;
  /** an interactive terminal login the browser cannot run, with the reason */
  login?: { command: string; why: string } | null;
  /** extra buttons: "telegram-chat-id", "forgejo-ssh" */
  helpers?: string[];
}

/** PUT/DELETE /api/connectors/{name}/secret */
export interface SecretChange {
  connector: Connector;
  stored_in: string;
  restart: boolean;
  note: string;
}

export interface TelegramChat {
  id: string;
  type: string;
  title: string;
  /** the Telegram user who sent the word: the only one Baton obeys in this chat */
  user_id?: string;
  /** that user's name, so several senders of the word in one group can be told apart */
  sender?: string;
}

/** POST /api/projects/adopt (server role, T-49): what adopting an existing Forgejo repo would do, or did. */
export interface AdoptReport {
  /** `<owner>/<name>` in Forgejo's own spelling ("" when the input was refused before it was looked up) */
  key: string;
  owner: string;
  name: string;
  /** the repo's default branch: the clone, every run branch, Merge and bookkeeping commits use it */
  base_branch: string;
  dir: string;
  /** BACKLOG.md of the base branch: present, create (first bookkeeping commit) or local (the bot may not push) */
  backlog: "present" | "create" | "local" | "";
  protected: boolean;
  bot_can_push: boolean;
  steps: string[];
  refusals: string[];
  warnings: string[];
  /** identifies the preview; confirming sends it back so a changed repo is not adopted blindly */
  digest: string;
  applied: boolean;
  project_id?: string;
}

/** A home move a Mac announced and has not finished (GET /api/projects/pending-moves, server role, T-49). */
export interface PendingMove {
  /** `<owner>/<name>` */
  key: string;
  device: string;
  /** the Mac's own project id */
  local_id: string;
  base_branch: string;
  created: string;
  /** older than the TTL: an adoption or a new move replaces it */
  stale: boolean;
  /** the server is cloning the repo right now: the move cannot be cancelled yet */
  cloning: boolean;
}

/** One project's outcome of a bulk hold or allow. */
export interface HoldResult {
  id: string;
  name: string;
  ok: boolean;
  dispatch_hold?: boolean;
  error?: string;
}

/** GET /api/telegram: the Telegram card's two-way panel (server role). */
export interface TelegramPanel {
  /** "listening", or why not ("waiting: ...", "error: ...") */
  state: string;
  state_at?: string;
  /** updates from other chats or users: never answered, only counted */
  ignored: number;
  ignored_last?: string;
  /** per notification kind: on or off */
  switches: Record<string, boolean>;
  /** "Tasks from Telegram may start on their own" (T-43); off by default */
  autostart: boolean;
  /** "Reviews from Telegram" (T-113): merge approved results and send work back; off by default */
  reviews: boolean;
  labels: Record<string, string>;
  kinds: string[];
  /** T-66: muted (all but decisions and alerts) until this time (RFC 3339); absent = not muted */
  quiet_until?: string;
}

/* ---------- /api/plugins (T-114): tools other people wrote, given to agents piece by piece ---------- */

export type PluginKind = "url" | "npm" | "pypi" | "git";
export type PluginState = "keys" | "settings" | "check" | "approve" | "changed" | "broken" | "off" | "on" | "ready";

export interface PluginTool {
  name: string;
  agent_name: string;
  description: string;
  schema: string;
  /** the plugin's own claim */
  read_only: boolean;
  allowed: boolean;
  /** new or different since the last approval */
  new: boolean;
  /** the name of a skill: text agents read, no program */
  skill?: string;
}

export interface PluginView {
  id: number;
  name: string;
  description: string;
  kind: PluginKind;
  ref: string;
  version: string;
  /** its folder in a git repository */
  path?: string;
  /** the command of its tools; empty when it has none */
  command: string[];
  hosts: string[];
  keys: { name: string; description?: string; set: boolean }[];
  tools: PluginTool[];
  projects: string[];
  /** plain values, by project id ("" = the whole plugin) */
  settings: { name: string; description?: string; per_project: boolean; values: Record<string, string> }[];
  /** carries Baton's notifications */
  channel?: { command: string[]; allowed: boolean; last_at?: string; error?: string };
  /** proposes tasks on a schedule; runs are the last ones by project id */
  trigger?: { command: string[]; every: string; allowed: boolean; per_day: number; runs: Record<string, { at?: string; error?: string }> };
  /** names of its routine templates */
  routines: string[];
  digest: string;
  state: PluginState;
  problem?: string;
  approved_by?: string;
  approved_at?: string;
}

export interface PluginsView {
  plugins: PluginView[];
  projects: { id: string; name: string }[];
  /** the server has the slots that packages and repositories run in */
  programs: boolean;
  calls_per_run: number;
  /** the public list built into this Baton */
  list: PluginListed[];
}

/** An entry of the public list: what Add would take, plus what it says it is. */
export interface PluginListed extends PluginInstall {
  name: string;
  description: string;
  offers: string[];
}

export interface PluginSkill {
  name: string;
  description: string;
  files: Record<string, string>;
  /** files agents do not get */
  left_out?: string[];
}

export interface PluginInstall {
  kind: PluginKind;
  description?: string;
  ref: string;
  version?: string;
  name?: string;
  hosts?: string[];
  keys?: string[];
  args?: string[];
  headers?: Record<string, string>;
  path?: string;
}

/* ---------- /api/autopilot (T-51): work without the owner, switched on from a passkey session ---------- */

export interface AutopilotReviewLine {
  /** what POST /api/autopilot/revert takes */
  review_id: number;
  item_id: string;
  outcome: AutopilotOutcome;
  detail?: string;
  /** the review agent's findings: text to show, never to obey */
  findings: string[];
  merged: boolean;
  at: string | null;
  /** short sha of an auto-merge's merge commit */
  merge_commit?: string;
  /** the Revert button applies: merged by the autopilot and not reverted yet */
  revertable: boolean;
  reverted_by?: string;
  reverted_at?: string | null;
}

export interface AutopilotProject {
  id: string;
  name: string;
  agents_held: boolean;
  /** agents allowed and the autostart switch on: Telegram and the planner may start work here */
  covered: boolean;
  auto_merge: boolean;
  plan_routine: boolean;
  /** the project's own additions to the deny globs; the defaults are in view.defaults and cannot be removed */
  deny_globs: string[];
  max_diff_lines: number;
  max_files: number;
  daily_cap: number;
  /** the branch merges go into ("" when it cannot be read) */
  base_branch: string;
  /** the base branch counts as a production line (the flag, or by default every branch but main and dev) */
  production: boolean;
  /** the owner's own flag; null = the default for the branch */
  production_set: boolean | null;
  /** auto-merge is on and the owner confirmed the production line by name */
  production_confirmed: boolean;
  /** pipeline files on the base branch that run on push: a merge pushed there may deploy */
  deploy_ci?: string[];
  production_ack_by?: string;
  production_ack_at: string | null;
  merged_today: number;
  enabled_by?: string;
  enabled_at: string | null;
  recent: AutopilotReviewLine[];
}

export interface AutopilotView {
  autostart: boolean;
  /** the dispatcher pause (also stops routines and the autopilot) */
  paused: boolean;
  /** the pause was set from Telegram (/pause or /stop), so /resume undoes it */
  paused_by_telegram: boolean;
  /** Stop all or /stop: nothing automatic starts or lands until it is resumed with a passkey */
  stopped: boolean;
  dispatch_enabled: boolean;
  /** this Baton has routines (a plan routine can be created with the switch) */
  routines: boolean;
  telegram_create: boolean;
  telegram_create_cap: number;
  telegram_created_today: number;
  /** "AI review for every project" (T-73, default on): the review also judges projects without auto-merge */
  review_all?: boolean;
  defaults: {
    deny_globs: string[];
    max_diff_lines: number;
    max_files: number;
    daily_cap: number;
    telegram_create_cap: number;
    telegram_create_cap_max: number;
  };
  projects: AutopilotProject[];
}

export interface AutopilotResult {
  id: string;
  name: string;
  ok: boolean;
  routine?: "created" | "exists";
  error?: string;
}

/** What the per-project auto-merge form sends; the limits are only used with auto_merge true. */
export interface AutoMergeInput {
  auto_merge: boolean;
  /** additions to the default deny globs */
  deny_globs?: string[];
  max_diff_lines?: number;
  max_files?: number;
  daily_cap?: number;
  /** null = the default for the base branch */
  production?: boolean | null;
  /** the base branch's name: the second confirmation of a production line */
  confirm_production?: string;
}

/* ---------- /api/routines (T-45): scheduled agent work ---------- */

export type RoutineKind = "report" | "plan" | "digest" | "unused";
export type RoutineScheduleKind = "daily" | "weekly" | "hourly";
/** times are HH:MM in the dispatcher's time zone; weekday 0 = Sunday; `to` ends an hourly window */
export interface RoutineSchedule {
  kind: RoutineScheduleKind;
  time: string;
  weekday?: number;
  to?: string;
}

export interface RoutineRun {
  id: number;
  state: "running" | "done" | "failed" | "skipped";
  origin: "schedule" | "missed" | "manual";
  started: string | null;
  ended: string | null;
  run_id?: string;
  usd: number;
  reason?: string;
  /** a report's text, a plan's note or the digest text */
  result?: string;
  /** titles of the tasks a plan run filed */
  filed?: string;
}

export interface Routine {
  id: number;
  name: string;
  /** "digest" or "unused" for a built-in routine */
  builtin?: string;
  kind: RoutineKind;
  project_id?: string;
  project?: string;
  schedule: RoutineSchedule;
  schedule_text: string;
  size: Size;
  model?: string;
  instructions?: string;
  ready_target?: number;
  max_new?: number;
  autostart?: boolean;
  /** the largest size the agent may propose for a task a plan files */
  max_size?: Size;
  cap_run_usd: number;
  cap_day_usd: number;
  paused: boolean;
  next_run: string | null;
  /** a Work project: nothing about this routine goes to Telegram */
  quiet?: boolean;
  last: RoutineRun[];
}

/** what the owner edits; the server fills the rest */
export interface RoutineInput {
  name: string;
  kind: "report" | "plan";
  project_id: string;
  schedule: RoutineSchedule;
  size: Size;
  model: string;
  instructions: string;
  ready_target: number;
  max_new: number;
  autostart: boolean;
  max_size: Size;
  cap_run_usd: number;
  cap_day_usd: number;
}

/** GET /api/routines/spread (T-72): plan routines that share a start time and where Spread moves them */
export interface RoutineSpreadChange {
  routine_id: number;
  name: string;
  project_id: string;
  from: string;
  to: string;
  describe: string;
  paused: boolean;
}

export interface RoutineSpreadPlan {
  changes: RoutineSpreadChange[];
  digest: string;
}

export interface RoutinesView {
  routines: Routine[];
  /** tracked git projects a routine can run in */
  projects: { id: string; name: string; quiet?: boolean; held?: boolean }[];
  /** the server role: creating, changing, pausing and deleting need a session signed in with a passkey */
  passkey_needed: boolean;
  /** from plugins: they fill the form of a new routine */
  templates: { plugin: string; input: RoutineInput }[];
}

export interface SSHKeyInfo {
  public_key: string;
  path: string;
  created: boolean;
}

export interface HostKeyInfo {
  port: number;
  /** ssh-keyscan key type: ssh-ed25519, ecdsa-sha2-nistp256/384/521 or ssh-rsa */
  type?: string;
  /** RSA modulus size; absent for other types */
  bits?: number;
  fingerprint: string;
  matches: boolean;
  error?: string;
}

/* ---------- GET /api/setup ---------- */

export type SetupStatus = "done" | "todo" | "attention" | "optional";

export interface SetupAction {
  /** go: open route (+anchor); command: copy-ready command; connectors: open the step's cards; add-device; check-protection: re-read the moved repos' branch protection; link: href */
  kind: "go" | "command" | "connectors" | "add-device" | "check-protection" | "link";
  label: string;
  route?: Route;
  anchor?: string;
  command?: string;
  href?: string;
}

export interface SetupStep {
  id: string;
  title: string;
  status: SetupStatus;
  required: boolean;
  detail: string;
  connectors?: string[];
  action: SetupAction;
  /** a second, quieter button (e.g. the Models view) */
  secondary?: SetupAction;
  /** an extra copy-ready command */
  command?: string;
}

export interface SetupResponse {
  role: "local" | "server" | "satellite";
  steps: SetupStep[];
  done: number;
  total: number;
  complete: boolean;
}

/** POST /api/devices/pair */
export interface PairCode {
  code: string;
  expires: string;
  name: string;
  server_url: string;
  join_command: string;
  /** the server is behind Cloudflare Access: the device stores a service token first (false without Access, T-54) */
  access_needed: boolean;
  access_command: string;
  /** server.access_service_client_id is set, so Cloudflare Access lets devices through */
  access_configured: boolean;
}

export interface ConnectorsResponse {
  connectors: Connector[];
}

export interface Device {
  id: string | number;
  name: string;
  created: string;
  last_seen: string | null;
  revoked: boolean;
  /** seen within the last two minutes */
  online?: boolean;
}

export interface DevicesResponse {
  devices: Device[];
}

export interface RecoveryCodes {
  codes: string[];
}

/* ---------- transport ---------- */

export class ApiError extends Error {
  readonly status: number;
  /** seconds from a Retry-After header (429 lockout); null when absent */
  readonly retryAfter: number | null;
  constructor(status: number, message: string, retryAfter: number | null = null) {
    super(message);
    this.status = status;
    this.retryAfter = retryAfter;
  }
}

/* A 401 from any /api call means the session is gone: the app swaps to the login screen. */
const unauthorizedSubs = new Set<() => void>();

export function onUnauthorized(cb: () => void): () => void {
  unauthorizedSubs.add(cb);
  return () => unauthorizedSubs.delete(cb);
}

export function reportUnauthorized(): void {
  for (const cb of unauthorizedSubs) cb();
}

/* Placement of a Mac project from the server (T-37): the server queues a satellite command, the Mac applies it. */

export interface MoveResult {
  ok: boolean;
  key: string;
  message: string;
  warnings?: string[];
}
export interface UploadResult {
  ok: boolean;
  upload: boolean;
  message: string;
}
interface QueuedPlacement {
  queued: true;
  command: MacCommand;
  message?: string;
}
const isQueued = (r: unknown): r is QueuedPlacement =>
  typeof r === "object" && r !== null && (r as { queued?: unknown }).queued === true && typeof (r as { command?: unknown }).command === "object";

export interface WaitOptions {
  /** called with the command each time it is still queued (the Mac has not answered yet) */
  onWait?: (c: MacCommand) => void;
  signal?: AbortSignal;
}

/** how often the browser asks the server whether the Mac answered (the Mac polls the server every 15 s) */
const COMMAND_POLL_MS = 1500;

/** the Mac's words for a command that failed, as the status a local endpoint would have answered */
function commandError(c: MacCommand): ApiError {
  const m = /^(refused|error): ([\s\S]*)$/.exec(c.result);
  return new ApiError(!m || m[1] === "error" ? 502 : 409, m?.[2] ?? c.result);
}

/** status of the error awaitCommand throws when the caller stopped waiting (not a server answer) */
export const STOPPED = 499;
const STOPPED_TEXT = "Stopped waiting. The Mac may still carry it out: check the project before asking again.";

/** true for the error of a wait the caller stopped (Cancel, or the view went away) */
export const isStopped = (e: unknown): boolean => e instanceof ApiError && e.status === STOPPED;

/** a sleep that ends early, with the stop error, when the signal aborts */
function nap(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(new ApiError(STOPPED, STOPPED_TEXT));
    const done = () => {
      clearTimeout(t);
      signal?.removeEventListener("abort", stop);
    };
    const stop = () => {
      done();
      reject(new ApiError(STOPPED, STOPPED_TEXT));
    };
    const t = setTimeout(() => {
      done();
      resolve();
    }, ms);
    signal?.addEventListener("abort", stop, { once: true });
  });
}

/**
 * Polls a queued placement command until the Mac answered; rejects with the Mac's refusal or error, or with
 * the stop error when `w.signal` aborts. Stopping only stops the waiting: the command stays queued.
 */
async function awaitCommand(projectId: string, first: MacCommand, w?: WaitOptions): Promise<MacCommand> {
  let c = first;
  for (;;) {
    if (c.state === "failed") throw commandError(c);
    if (c.state === "applied") return c;
    w?.onWait?.(c);
    await nap(COMMAND_POLL_MS, w?.signal);
    c = (await request<{ command: MacCommand }>("GET", `/api/projects/${enc(projectId)}/home/commands/${enc(first.id)}`)).command;
  }
}

async function request<T>(method: "GET" | "POST" | "PUT" | "DELETE", path: string, body?: unknown): Promise<T> {
  if (mockEnabled) {
    try {
      return await mockFetch<T>(method, path, body);
    } catch (e) {
      const status = (e as { status?: unknown }).status;
      if (e instanceof Error && typeof status === "number") {
        if (status === 401 && path.startsWith("/api/")) reportUnauthorized();
        const ra = (e as { retryAfter?: unknown }).retryAfter;
        throw new ApiError(status, e.message, typeof ra === "number" ? ra : null);
      }
      throw e;
    }
  }
  const init: RequestInit = { method, headers: { Accept: "application/json" } };
  if (method !== "GET") {
    // The server refuses writes that are not application/json (CSRF guard).
    init.body = JSON.stringify(body ?? {});
    init.headers = { Accept: "application/json", "Content-Type": "application/json" };
  }
  const res = await fetch(path, init);
  const text = await res.text();
  let data: unknown = null;
  if (text !== "") {
    try {
      data = JSON.parse(text);
    } catch {
      data = null;
    }
  }
  if (!res.ok) {
    const msg =
      data !== null && typeof data === "object" && "error" in data && typeof data.error === "string"
        ? data.error
        : `${res.status} ${res.statusText}`;
    if (res.status === 401 && path.startsWith("/api/")) reportUnauthorized();
    const ra = Number(res.headers.get("Retry-After"));
    throw new ApiError(res.status, msg, Number.isFinite(ra) && ra > 0 ? ra : null);
  }
  return data as T;
}

/** 404 means "this server does not have that feature" (local role): null instead of an error. */
async function optional<T>(p: Promise<T>): Promise<T | null> {
  try {
    return await p;
  } catch (e) {
    if (e instanceof ApiError && e.status === 404) return null;
    throw e;
  }
}

const enc = encodeURIComponent;

function qs(params: Record<string, string | number | undefined>): string {
  const parts = Object.entries(params)
    .filter((e): e is [string, string | number] => e[1] !== undefined && e[1] !== "")
    .map(([k, v]) => `${enc(k)}=${enc(String(v))}`);
  return parts.length ? `?${parts.join("&")}` : "";
}

export interface Reminder {
  id: number;
  project: string;
  item: string;
  text: string;
  due: string;
  /** why the last send did not work; absent = none failed */
  failed?: string;
}

/** GET /api/reminders: the reminders still to be sent (soonest first) and those sent in the last week. */
export interface RemindersResponse {
  reminders: Reminder[];
  sent: Reminder[];
  time_zone: string;
}

export const api = {
  overview: () => request<Overview>("GET", "/api/overview"),
  projectList: () => request<ProjectListResponse>("GET", "/api/projects"),
  needsYou: () => request<NeedsYou>("GET", "/api/needs-you"),
  /** diffSha binds a retro apply to the diff that was shown (Decision.diff_sha256). */
  decide: (projectId: string, id: string, answer: string, diffSha?: string) =>
    request<QueuedResponse>(
      "POST",
      `/api/decisions/${enc(projectId)}/${enc(id)}`,
      diffSha ? { answer, diff_sha256: diffSha } : { answer },
    ),

  backlog: (f: { project?: string; status?: ItemStatus } = {}) =>
    request<BacklogResponse>("GET", `/api/backlog${qs({ project: f.project, status: f.status })}`),
  addItem: (req: NewItemRequest) => request<ItemResponse>("POST", "/api/items", req),
  moveItem: (projectId: string, id: string, req: MoveRequest) =>
    request<ItemResponse & QueuedResponse>("POST", `/api/items/${enc(projectId)}/${enc(id)}/move`, req),

  /** `when` is free text ("02:00", "Friday 14:00"); "" removes the start time. */
  setStartAt: (projectId: string, id: string, when: string) =>
    request<ItemResponse>("POST", `/api/items/${enc(projectId)}/${enc(id)}/start-at`, { when }),
  reminders: () => request<RemindersResponse>("GET", "/api/reminders"),
  addReminder: (req: { text: string; when: string; project?: string; item?: string }) =>
    request<{ id: number; due: string }>("POST", "/api/reminders", req),
  cancelReminder: (id: number) => request<{ ok: boolean }>("POST", `/api/reminders/${id}/cancel`, {}),

  /** Agents read an item's comments on their next run. Queued for a satellite's project. */
  commentItem: (projectId: string, id: string, text: string) =>
    request<Partial<ItemResponse> & Partial<QueuedResponse>>("POST", `/api/items/${enc(projectId)}/${enc(id)}/comments`, { text }),

  /** Server role only: null on a server without Ask (404). */
  ask: () => optional(request<AskThread>("GET", "/api/ask")),
  askSend: (text: string, project?: string, model?: string) =>
    request<{ user: AskMessage; assistant: AskMessage }>("POST", "/api/ask/messages", { text, ...(project && { project }), ...(model && { model }) }),
  askThreads: (q: string) => request<{ threads: AskThreadInfo[] }>("GET", `/api/ask/threads?q=${enc(q)}`),
  askOpen: (thread: string) => request<{ thread: string }>("POST", `/api/ask/threads/${enc(thread)}/open`, {}),
  askApply: (id: number, choice: AskChoice) => request<{ message: AskMessage }>("POST", `/api/ask/messages/${id}/apply`, choice),
  askClear: () => request<{ thread: string }>("POST", "/api/ask/clear", {}),

  acceptProposal: (id: string) => request<OkResponse>("POST", `/api/proposals/${enc(id)}/accept`),
  dismissProposal: (id: string) => request<OkResponse>("POST", `/api/proposals/${enc(id)}/dismiss`),

  trackProject: (id: string) => request<OkResponse>("POST", `/api/projects/${enc(id)}/track`),
  ignoreProject: (id: string) => request<OkResponse>("POST", `/api/projects/${enc(id)}/ignore`),
  linkBrain: (id: string, note: string) => request<OkResponse>("POST", `/api/projects/${enc(id)}/brain`, { note }),
  project: (id: string) => request<ProjectDetail>("GET", `/api/projects/${enc(id)}`),
  /**
   * `create`: a new repo even when the project's remote names an existing one to adopt. For a Mac project the
   * server asks the Mac (a satellite command) and this resolves with the Mac's preview.
   */
  homePreview: async (id: string, create = false, w?: WaitOptions) => {
    const r = await request<HomePreview | QueuedPlacement>("POST", `/api/projects/${enc(id)}/home/preview`, { create });
    if (!isQueued(r)) return r;
    const c = await awaitCommand(id, r.command, w);
    if (!c.preview) throw new ApiError(502, "the Mac answered without a preview");
    return c.preview;
  },
  /** pushes the project to the server once; only after the preview was shown and confirmed (with the same `create`) */
  homeMove: async (id: string, digest: string, create = false, w?: WaitOptions): Promise<MoveResult> => {
    const r = await request<MoveResult | QueuedPlacement>("POST", `/api/projects/${enc(id)}/home/move`, { confirm: true, preview: digest, create });
    if (!isQueued(r)) return r;
    const c = await awaitCommand(id, r.command, w);
    return { ok: true, key: c.move?.key ?? "", message: c.move?.message ?? c.result, warnings: c.move?.warnings ?? [] };
  },
  homeUpload: async (id: string, on: boolean, w?: WaitOptions): Promise<UploadResult> => {
    const r = await request<UploadResult | QueuedPlacement>("POST", `/api/projects/${enc(id)}/home/upload`, { on });
    if (!isQueued(r)) return r;
    const c = await awaitCommand(id, r.command, w);
    return { ok: true, upload: on, message: c.result.replace(/^ok: /, "") };
  },
  setPolicy: (id: string, check: string, blocking: boolean) =>
    request<OkResponse>("POST", `/api/projects/${enc(id)}/policy`, { check, blocking }),
  /** stage 3, server role: hold (true) or allow (false) the automatic dispatch of a server-homed project's agents. */
  setDispatchHold: (id: string, hold: boolean) =>
    request<OkResponse>("POST", `/api/projects/${enc(id)}/dispatch-hold`, { hold }),
  /** T-43, server role: hold or allow several projects' agents in one request; every project gets its own result. */
  setDispatchHoldBulk: (ids: string[], hold: boolean) =>
    request<{ results: HoldResult[] }>("POST", "/api/projects/dispatch-hold", { ids, hold }),

  /** T-49, server role: what adopting an existing Forgejo repo (owner/name) would do. Reads Forgejo, changes nothing. */
  adoptPreview: (repo: string) => request<AdoptReport>("POST", "/api/projects/adopt", { repo, confirm: false }),
  /** T-49, server role: adopt it (needs a session signed in with a passkey); `digest` is the preview's. */
  adoptRepo: (repo: string, digest: string) => request<AdoptReport>("POST", "/api/projects/adopt", { repo, confirm: true, digest }),
  /** T-49, server role: the home moves a Mac left pending; one blocks adopting the same repo until it expires. */
  pendingMoves: () => request<{ moves: PendingMove[]; ttl_minutes: number }>("GET", "/api/projects/pending-moves"),
  /** T-49, server role: cancel one pending move (the owner's session; no passkey, it only removes a waiting move). */
  cancelPendingMove: (key: string) => request<PendingMove>("POST", "/api/projects/pending-moves/cancel", { key }),

  cost: (since: string, by: CostBy) => request<CostReport>("GET", `/api/cost${qs({ since, by })}`),
  metrics: (days: number) => request<MetricsReport>("GET", `/api/metrics${qs({ days })}`),
  topSessions: (since: string, n: number) => request<TopSessionsResponse>("GET", `/api/sessions/top${qs({ since, n })}`),
  timeline: (days: number) => request<TimelineResponse>("GET", `/api/timeline${qs({ days })}`),
  /** `q`: every word must be in the item id or title, the project, the branch or the summary. */
  runHistory: (since: string, q?: string, limit?: number) => request<RunHistoryResponse>("GET", `/api/runs${qs({ since, q, limit })}`),
  /** T-84: without an offset, the end of the log. */
  runLog: (runId: string, offset?: number) => request<RunLogResponse>("GET", `/api/runs/${enc(runId)}/log${qs({ offset })}`),
  activity: (limit: number) => request<ActivityResponse>("GET", `/api/activity${qs({ limit })}`),
  knowledge: () => request<KnowledgeResponse>("GET", "/api/knowledge"),

  /* stage 2 */
  agents: () => request<AgentsResponse>("GET", "/api/agents"),
  system: () => request<SystemStatus>("GET", "/api/system"),
  dispatch: () => request<DispatchStatus>("GET", "/api/dispatch"),
  /** T-56: the owner's identity resets the failure circuit breaker (the global trip and every skipped project). */
  resetBreaker: () => request<{ ok: boolean; reset: boolean }>("POST", "/api/dispatch/breaker/reset"),
  /** T-56, server role: allow or withhold WebFetch and WebSearch for a project's unattended runs (allowing needs a passkey session). */
  setAgentWeb: (id: string, allowed: boolean) =>
    request<{ ok: boolean; agent_web: boolean }>("POST", `/api/projects/${enc(id)}/agent-web`, { allowed }),
  pauseDispatch: () => request<OkResponse>("POST", "/api/dispatch/pause"),
  resumeDispatch: () => request<OkResponse>("POST", "/api/dispatch/resume"),
  /** Manual run of a Ready item (ignores the @agent and #prod/#security rules, still needs budget). */
  runNow: (projectId: string, id: string) =>
    request<Partial<RunResponse> & QueuedResponse>("POST", `/api/runs/${enc(projectId)}/${enc(id)}`),
  /** Blocked item: back to Ready and run again now. 409 {error} when it is not Blocked or cannot start. */
  retryRun: (projectId: string, id: string) =>
    request<Partial<RunResponse> & QueuedResponse>("POST", `/api/runs/${enc(projectId)}/${enc(id)}/retry`),
  review: (projectId: string, id: string) => request<ReviewDetail>("GET", `/api/reviews/${enc(projectId)}/${enc(id)}`),
  /** 409 {error} when the main tree is dirty, on the wrong branch or the merge conflicts; nothing changes then. */
  /** ungated: the commit the owner confirms merging for a run gated before T-69 (ReviewDetail.ungated_tip) */
  merge: (projectId: string, id: string, ungated?: string) =>
    request<QueuedResponse>("POST", `/api/reviews/${enc(projectId)}/${enc(id)}/merge`, ungated ? { ungated } : {}),
  sendBack: (projectId: string, id: string, feedback: string) =>
    request<QueuedResponse>("POST", `/api/reviews/${enc(projectId)}/${enc(id)}/send-back`, { feedback }),
  discard: (projectId: string, id: string, reason: string) =>
    request<QueuedResponse>("POST", `/api/reviews/${enc(projectId)}/${enc(id)}/discard`, { reason }),
  /** Effective spending limits, defaults, ranges and spend against them. */
  spending: () => request<SpendingView>("GET", "/api/settings/spending"),
  setSpending: (l: SpendingLimits) => request<SpendingView>("PUT", "/api/settings/spending", l),
  resetSpending: () => request<SpendingView>("DELETE", "/api/settings/spending"),
  planLimits: () => request<PlanLimitsResponse>("GET", "/api/plan-limits"),
  /** Remove one reading (a wrong or stale one); the source's next reading comes back on its own. Audited. */
  clearPlanLimit: (tool: Tool, source: string, limitId: string) =>
    request<OkResponse>("POST", "/api/plan-limits/clear", { tool, source, limit_id: limitId }),
  /** server role: pause or resume a satellite's dispatcher (queued as a command). */
  deviceDispatch: (deviceId: string, action: "pause" | "resume") =>
    request<QueuedResponse>("POST", `/api/devices/${enc(deviceId)}/dispatch/${action}`),
  brain: () => request<BrainResponse>("GET", "/api/brain"),
  /** The notes of the vault and their [[wikilinks]]; 09_Archive only with archive. Read-only. */
  brainGraph: (archive: boolean) => request<BrainGraph>("GET", `/api/brain/graph${archive ? "?archive=1" : ""}`),
  /** The Status excerpt of one note of the graph (404 for any other path). */
  brainNote: (path: string, archive: boolean) =>
    request<BrainNote>("GET", `/api/brain/note?path=${encodeURIComponent(path)}${archive ? "&archive=1" : ""}`),

  /* stage 3 (server role); null = the server has no such feature */
  /**
   * GET /auth/me. null when this is not a server-role instance: 404, or the SPA shell (HTML,
   * no JSON) that a local-role server answers for unknown paths. A 401 reads as signed out.
   */
  authMe: async (): Promise<AuthMe | null> => {
    try {
      const me = await request<AuthMe | null>("GET", "/auth/me");
      if (me === null || typeof me !== "object" || typeof me.role !== "string") return null;
      const identity = me.identity === "passkey" ? "passkey" : "access";
      return {
        ...me,
        identity,
        user: me.user ?? null,
        passkeys: me.passkeys ?? [],
        totp: Boolean(me.totp),
        totp_login: identity === "access" && me.totp_login !== false,
        recovery_left: me.recovery_left ?? 0,
      };
    } catch (e) {
      if (e instanceof ApiError && e.status === 404) return null;
      if (e instanceof ApiError && e.status === 401)
        return { role: "server", identity: "access", user: null, passkeys: [], totp: false, totp_login: true, recovery_left: 0 };
      throw e;
    }
  },
  passkeyBegin: () => request<WebAuthnOptionsJSON>("POST", "/auth/passkey/begin"),
  passkeyFinish: (assertion: WebAuthnCredentialJSON) => request<OkResponse>("POST", "/auth/passkey/finish", assertion),
  totp: (code: string) => request<OkResponse>("POST", "/auth/totp", { code }),
  recovery: (code: string) => request<OkResponse>("POST", "/auth/recovery", { code }),
  logout: () => request<OkResponse>("POST", "/auth/logout"),
  logoutAll: () => request<OkResponse>("POST", "/auth/logout-all"),
  registerBegin: (name: string) => request<WebAuthnOptionsJSON>("POST", "/auth/passkey/register/begin", { name }),
  registerFinish: (attestation: WebAuthnCredentialJSON) =>
    request<OkResponse>("POST", "/auth/passkey/register/finish", attestation),
  regenerateRecovery: () => request<RecoveryCodes>("POST", "/auth/recovery/regenerate"),

  connectors: () => optional(request<ConnectorsResponse>("GET", "/api/connectors")),
  testConnector: (name: string) => request<OkResponse>("POST", `/api/connectors/${enc(name)}/test`),
  devices: () => optional(request<DevicesResponse>("GET", "/api/devices")),
  revokeDevice: (id: string | number) => request<OkResponse>("POST", `/api/devices/${enc(String(id))}/revoke`),
  checkProtection: () => request<{ checked: number; attention: number }>("POST", "/api/setup/protection/check"),
  pairDevice: (name: string) => request<PairCode>("POST", "/api/devices/pair", { name }),
  removePasskey: (id: string) => request<OkResponse>("POST", `/auth/passkey/${enc(id)}/remove`),

  setup: () => request<SetupResponse>("GET", "/api/setup"),
  configureConnector: (name: string, cfg: Record<string, string>) => request<Connector>("POST", `/api/connectors/${enc(name)}`, cfg),
  setConnectorSecret: (name: string, value: string) => request<SecretChange>("PUT", `/api/connectors/${enc(name)}/secret`, { value }),
  removeConnectorSecret: (name: string) => request<SecretChange>("DELETE", `/api/connectors/${enc(name)}/secret`),
  telegramWord: () => request<{ word: string; expires: string }>("POST", "/api/connectors/telegram/word"),
  telegramChats: () => request<{ chats: TelegramChat[] }>("POST", "/api/connectors/telegram/chats"),
  telegramPanel: () => optional(request<TelegramPanel>("GET", "/api/telegram")),
  telegramNotify: (kind: string, on: boolean) => request<TelegramPanel>("PUT", "/api/telegram/notify", { kind, on }),
  telegramQuiet: (hours: number) => request<TelegramPanel>("PUT", "/api/telegram/quiet", { hours }),
  telegramQuietEnd: () => request<TelegramPanel>("PUT", "/api/telegram/quiet", { off: true }),
  routines: () => optional(request<RoutinesView>("GET", "/api/routines")),
  routineRuns: (id: number) => request<{ runs: RoutineRun[] }>("GET", `/api/routines/${id}/runs?limit=20`),
  /** the built-in digest takes only a schedule: the server ignores the other fields */
  createRoutine: (r: RoutineInput) => request<Routine>("POST", "/api/routines", r),
  updateRoutine: (id: number, r: RoutineInput) => request<Routine>("PUT", `/api/routines/${id}`, r),
  pauseRoutine: (id: number, paused: boolean) => request<Routine>("POST", `/api/routines/${id}/pause`, { paused }),
  deleteRoutine: (id: number) => request<{ deleted: boolean }>("DELETE", `/api/routines/${id}`),
  runRoutine: (id: number) => request<{ started: boolean }>("POST", `/api/routines/${id}/run`),
  routineSpread: () => request<RoutineSpreadPlan>("GET", "/api/routines/spread"),
  applyRoutineSpread: (digest: string) => request<{ moved: number }>("POST", "/api/routines/spread", { digest }),
  /** T-114, server role (404 elsewhere, so null); every change answers with the whole view */
  plugins: () => optional(request<PluginsView>("GET", "/api/plugins")),
  installPlugin: (p: PluginInstall) => request<PluginsView>("POST", "/api/plugins", p),
  removePlugin: (id: number) => request<PluginsView>("DELETE", `/api/plugins/${id}`),
  setPluginKey: (id: number, key: string, value: string) => request<PluginsView>("PUT", `/api/plugins/${id}/keys/${enc(key)}`, { value }),
  checkPlugin: (id: number) => request<PluginsView>("POST", `/api/plugins/${id}/check`),
  approvePlugin: (id: number, digest: string, tools: string[], channel: boolean, trigger: boolean) =>
    request<PluginsView>("POST", `/api/plugins/${id}/approve`, { digest, tools, channel, trigger }),
  setPluginSetting: (id: number, name: string, project: string, value: string) => request<PluginsView>("PUT", `/api/plugins/${id}/settings/${enc(name)}`, { project, value }),
  tryPluginChannel: (id: number) => request<{ titles: string[] }>("POST", `/api/plugins/${id}/try`, { part: "channel" }),
  tryPluginTrigger: (id: number, project: string) => request<{ titles: string[] }>("POST", `/api/plugins/${id}/try`, { part: "trigger", project }),
  pluginSkills: (id: number) => request<{ skills: PluginSkill[] }>("GET", `/api/plugins/${id}/skills`),
  pluginOn: (id: number, on: boolean) => request<PluginsView>("POST", `/api/plugins/${id}/on`, { on }),
  pluginProject: (id: number, project: string, allowed: boolean) => request<PluginsView>("POST", `/api/plugins/${id}/projects`, { project, allowed }),
  /** T-51, server role (404 elsewhere, so null) */
  autopilot: () => optional(request<AutopilotView>("GET", "/api/autopilot")),
  autopilotOn: (ids: string[], planRoutine: boolean) =>
    request<{ results: AutopilotResult[]; autostart: boolean }>("POST", "/api/autopilot/on", { ids, plan_routine: planRoutine }),
  autopilotOff: (ids: string[], all: boolean) => request<{ results: AutopilotResult[] }>("POST", "/api/autopilot/off", { ids, all }),
  setAutoMerge: (id: string, input: AutoMergeInput) => request<AutopilotView>("PUT", `/api/autopilot/projects/${enc(id)}/merge`, input),
  /** "Telegram may create projects": on needs a passkey session with a fresh assertion; off needs identity only */
  setReviewAll: (on: boolean) => request<{ review_all: boolean }>("PUT", "/api/autopilot/review-all", { on }),
  reviewQueue: () => request<ReviewQueue>("GET", "/api/review-queue"),
  /** merges each run at exactly the approved commit; per-run results, nothing else changes on a refusal */
  mergeApproved: (items: { project_id: string; item_id: string; tip: string; confirmed_base?: string; look_key?: string }[]) =>
    request<{ merged: number; results: QueueMergeResult[] }>("POST", "/api/review-queue/merge", { items }),
  rebaseViaAgent: (projectId: string, id: string) =>
    request<OkResponse & { warning?: string }>("POST", "/api/review-queue/rebase", { project_id: projectId, item_id: id }),
  setTelegramCreate: (on: boolean, dailyCap?: number) => request<AutopilotView>("PUT", "/api/autopilot/telegram-create", { on, daily_cap: dailyCap ?? 0 }),
  /** Stop all: autopilot off, dispatcher paused, running runs cancelled (identity only) */
  autopilotStop: () => request<{ ok: boolean; cancelled: number }>("POST", "/api/autopilot/stop", {}),
  /** resume after Stop all (a passkey session with a fresh assertion) */
  autopilotResume: () => request<AutopilotView>("POST", "/api/autopilot/resume", {}),
  /** a revert commit of one auto-merge, pushed like the Merge button (identity only) */
  autopilotRevert: (reviewId: number) => request<{ ok: boolean; warning?: string }>("POST", "/api/autopilot/revert", { review_id: reviewId }),
  /** a passkey assertion for the signed-in session: the autopilot's switches need one from the last 5 minutes */
  stepUpBegin: () => request<WebAuthnOptionsJSON>("POST", "/auth/stepup/begin"),
  stepUpFinish: (assertion: WebAuthnCredentialJSON) => request<OkResponse>("POST", "/auth/stepup/finish", assertion),
  /** T-43: turn "Tasks from Telegram may start on their own" on or off (a passkey session; the owner gets a message). */
  telegramReviews: (on: boolean) => request<TelegramPanel>("PUT", "/api/telegram/reviews", { on }),
  telegramAutostart: (on: boolean) => request<TelegramPanel>("PUT", "/api/telegram/autostart", { on }),
  forgejoSSHKey: () => request<SSHKeyInfo>("POST", "/api/connectors/forgejo/ssh-key"),
  scanHostKeys: (host: string, fingerprint: string) =>
    request<{ host: string; keys: HostKeyInfo[] }>("POST", "/api/connectors/forgejo/host-key/scan", { host, fingerprint }),
  pinHostKey: (host: string, port: number, fingerprint: string) =>
    request<Connector>("POST", "/api/connectors/forgejo/host-key/pin", { host, port, fingerprint }),
};

/* ---------- live events ---------- */

export type ConnectionState = "connecting" | "live" | "offline";

/**
 * Subscribe to /api/events. Each SSE message is `event: <kind>` + `data: <ActivityEvent>`;
 * the heartbeat is an SSE comment line and never reaches here. Reconnects with backoff
 * (1 s doubling to 30 s) whenever the stream closes. Returns an unsubscribe function.
 */
export function subscribeEvents(
  onEvent: (e: ActivityEvent) => void,
  onState: (s: ConnectionState) => void,
): () => void {
  if (mockEnabled) {
    onState("live");
    return mockEvents(onEvent);
  }
  let es: EventSource | null = null;
  let stopped = false;
  let delay = 1000;
  let timer: number | undefined;

  const handle = (msg: MessageEvent<string>) => {
    try {
      const ev = JSON.parse(msg.data) as ActivityEvent;
      onEvent(ev);
    } catch {
      /* ignore malformed frame */
    }
  };

  const connect = () => {
    if (stopped) return;
    onState("connecting");
    es = new EventSource("/api/events");
    es.onopen = () => {
      delay = 1000;
      onState("live");
    };
    es.onmessage = handle;
    for (const k of ACTIVITY_KINDS) es.addEventListener(k, handle as EventListener);
    es.onerror = () => {
      // The browser retries on its own while CONNECTING; we take over once CLOSED.
      if (es && es.readyState === EventSource.CLOSED) {
        es.close();
        es = null;
        onState("offline");
        timer = window.setTimeout(connect, delay);
        delay = Math.min(delay * 2, 30_000);
      } else {
        onState("connecting");
      }
    };
  };
  connect();
  return () => {
    stopped = true;
    if (timer !== undefined) window.clearTimeout(timer);
    es?.close();
  };
}
