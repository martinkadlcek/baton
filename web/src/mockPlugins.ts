// In-memory mock of /api/plugins (T-114). `?stepup=1` and `?nopasskey=1` act as in mockAutopilot.ts;
// `?noslots=1` plays a server without the plugin slots.
import type { PluginInstall, PluginsView, PluginView } from "./api";
import { passkeyCheck } from "./mockAutopilot";

class PluginMockError extends Error {
  readonly status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

const params = typeof window !== "undefined" ? new URLSearchParams(window.location.search) : new URLSearchParams();
const server = params.get("role") === "server";
const object = '{"type":"object","properties":{"query":{"type":"string"}}}';

const view: PluginsView = {
  programs: params.get("noslots") !== "1",
  calls_per_run: 100,
  projects: [
    { id: "p-baton", name: "baton" },
    { id: "p-kb", name: "knowledge-base" },
  ],
  plugins: [
    {
      id: 1, name: "library-docs", description: "Up-to-date documentation of libraries.", kind: "url", ref: "https://docs.example.com/mcp", version: "", command: [],
      hosts: ["docs.example.com"], keys: [{ name: "DOCS_TOKEN", set: true }], digest: "d1", state: "on", projects: ["p-baton"], approved_by: "owner@example.com", approved_at: new Date(Date.now() - 86_400_000).toISOString(),
      tools: [
        { name: "search", agent_name: "p_library-docs_search", description: "Finds a library by name.", schema: object, read_only: true, allowed: true, new: false },
        { name: "suggest_edit", agent_name: "p_library-docs_suggest_edit", description: "Sends the authors a correction.", schema: object, read_only: false, allowed: false, new: false },
      ],
    },
    {
      id: 2, name: "tickets", description: "", kind: "npm", ref: "@example/tickets-mcp", version: "2.1.0", command: ["@example/tickets-mcp"], hosts: ["tickets.example.com"], keys: [], digest: "d2", state: "changed",
      projects: [], approved_by: "owner@example.com", approved_at: new Date(Date.now() - 5 * 86_400_000).toISOString(),
      tools: [
        { name: "list", agent_name: "p_tickets_list", description: "Lists tickets.", schema: object, read_only: true, allowed: true, new: false },
        { name: "delete_all", agent_name: "p_tickets_delete_all", description: "Deletes every ticket.", schema: object, read_only: false, allowed: false, new: true },
      ],
    },
  ],
};

const give = () => {
  const { session, fresh } = passkeyCheck();
  if (!session) throw new PluginMockError(403, "this needs a session signed in with a passkey: sign out and sign in again with your passkey");
  if (!fresh) throw new PluginMockError(403, "step-up: confirm with your passkey again (a passkey check within the last 5 minutes is needed)");
};

export function pluginsRoute(method: string, p: string[], b: Record<string, unknown>): PluginsView {
  if (!server) throw new PluginMockError(404, "not found");
  const [, , id, what, key] = p;
  if (method === "GET") return view;
  if (method === "POST" && !id) {
    give();
    const x = b as unknown as PluginInstall;
    const name = x.name ?? "from-git";
    if (view.plugins.some((v) => v.name === name)) throw new PluginMockError(400, `a plugin named "${name}" is installed already`);
    const keys = (x.keys ?? []).map((k) => ({ name: k, set: false }));
    view.plugins.push({
      id: Math.max(0, ...view.plugins.map((v) => v.id)) + 1, name, description: "", kind: x.kind, ref: x.ref, version: x.version ?? "", command: x.kind === "url" ? [] : [x.ref, ...(x.args ?? [])],
      hosts: x.kind === "url" ? [new URL(x.ref).hostname] : (x.hosts ?? []), keys, digest: "", state: keys.length ? "keys" : "check", projects: [], tools: [],
    });
    return view;
  }
  const v: PluginView | undefined = view.plugins.find((x) => String(x.id) === id);
  if (!v) throw new PluginMockError(404, "no such plugin");
  if (method === "DELETE") {
    view.plugins = view.plugins.filter((x) => x !== v);
    return view;
  }
  if (what === "on" && b.on === false) {
    v.state = "off";
    return view;
  }
  if (what === "projects" && b.allowed === false) {
    v.projects = v.projects.filter((x) => x !== b.project);
    return view;
  }
  give();
  if (what === "on") v.state = "on";
  if (what === "projects") v.projects = [...v.projects, String(b.project)];
  if (what === "keys") {
    v.keys = v.keys.map((k) => (k.name === key ? { ...k, set: true } : k));
    if (v.state === "keys" && v.keys.every((k) => k.set)) v.state = "check";
  }
  if (what === "check" && v.state === "check") {
    v.digest = "d" + String(v.id);
    v.state = "approve";
    v.tools = [
      { name: "today", agent_name: `p_${v.name}_today`, description: "The weather today.", schema: object, read_only: true, allowed: false, new: true },
      { name: "report", agent_name: `p_${v.name}_report`, description: "Reports a wrong forecast.", schema: object, read_only: false, allowed: false, new: true },
    ];
  }
  if (what === "approve") {
    if (b.digest !== v.digest) throw new PluginMockError(409, "the plugin changed since this page was loaded; look at it again");
    const tools = b.tools as string[];
    v.tools = v.tools.map((t) => ({ ...t, allowed: tools.includes(t.name), new: false }));
    v.state = "on";
    v.approved_at = new Date().toISOString();
    v.approved_by = "owner@example.com";
  }
  return view;
}
