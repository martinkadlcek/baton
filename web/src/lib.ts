import { useCallback, useEffect, useLayoutEffect, useRef, useState, useSyncExternalStore, type RefObject } from "react";
import type { ActivityEvent } from "./api";

/* ---------- refresh bus: live events bump a version, queries refetch ---------- */

let version = 0;
const subs = new Set<() => void>();
let pending: number | undefined;

/** Ask every mounted query to refetch (debounced so bursts collapse). */
export function invalidate(immediate = false): void {
  const bump = () => {
    pending = undefined;
    version++;
    for (const s of subs) s();
  };
  if (immediate) {
    if (pending !== undefined) window.clearTimeout(pending);
    bump();
    return;
  }
  if (pending === undefined) pending = window.setTimeout(bump, 250);
}

function useVersion(): number {
  return useSyncExternalStore(
    (cb) => {
      subs.add(cb);
      return () => subs.delete(cb);
    },
    () => version,
  );
}

export interface Query<T> {
  data: T | undefined;
  error: string | null;
  loading: boolean;
  reload: () => void;
}

/** Fetch on mount, when deps change and when the live bus fires. Keeps stale data while refetching. */
export function useQuery<T>(fn: () => Promise<T>, deps: readonly unknown[]): Query<T> {
  const v = useVersion();
  const [data, setData] = useState<T | undefined>(undefined);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [tick, setTick] = useState(0);
  const fnRef = useRef(fn);
  useLayoutEffect(() => {
    fnRef.current = fn;
  });

  useEffect(() => {
    let alive = true;
    // Marks a refetch as in flight; it is the fetch-on-change pattern this hook exists for.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    setLoading(true);
    fnRef
      .current()
      .then((d) => {
        if (!alive) return;
        setData(d);
        setError(null);
      })
      .catch((e: unknown) => {
        if (!alive) return;
        setError(e instanceof Error ? e.message : String(e));
      })
      .finally(() => {
        if (alive) setLoading(false);
      });
    return () => {
      alive = false;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [v, tick, ...deps]);

  const reload = useCallback(() => setTick((t) => t + 1), []);
  return { data, error, loading, reload };
}

/* ---------- live event bus: App owns the one SSE stream, views listen here ---------- */

const liveSubs = new Set<(e: ActivityEvent) => void>();

export function publishLive(e: ActivityEvent): void {
  for (const s of liveSubs) s(e);
}

/** Call cb for every live SSE event while mounted. */
export function useLiveEvents(cb: (e: ActivityEvent) => void): void {
  const ref = useRef(cb);
  useLayoutEffect(() => {
    ref.current = cb;
  });
  useEffect(() => {
    const fn = (e: ActivityEvent) => ref.current(e);
    liveSubs.add(fn);
    return () => {
      liveSubs.delete(fn);
    };
  }, []);
}

/* ---------- hash router ---------- */

export type Route = "ask" | "setup" | "network" | "projects" | "agents" | "board" | "timeline" | "costs" | "brain" | "map" | "models" | "routines" | "autopilot" | "plugins" | "settings";
export const ROUTES: readonly Route[] = ["ask", "setup", "network", "projects", "agents", "board", "timeline", "costs", "brain", "map", "models", "routines", "autopilot", "plugins", "settings"];

function parseHash(): { route: Route; params: URLSearchParams } {
  const raw = window.location.hash.replace(/^#\/?/, "");
  const [rawPath = "", query = ""] = raw.split("?");
  // Stage 1 links to #/knowledge keep working: the Brain view replaced it.
  const path = rawPath === "knowledge" ? "brain" : rawPath;
  const route = (ROUTES as readonly string[]).includes(path) ? (path as Route) : "network";
  return { route, params: new URLSearchParams(query) };
}

export function useRoute(): { route: Route; params: URLSearchParams } {
  const hash = useSyncExternalStore(
    (cb) => {
      window.addEventListener("hashchange", cb);
      return () => window.removeEventListener("hashchange", cb);
    },
    () => window.location.hash,
  );
  // hash is the dependency; parseHash reads the same value
  void hash;
  return parseHash();
}

export function href(route: Route, params?: Record<string, string>): string {
  const q = params ? new URLSearchParams(params).toString() : "";
  return `#/${route}${q ? `?${q}` : ""}`;
}

/* ---------- formatting ---------- */

export function timeAgo(ts: string | null, now = Date.now()): string {
  if (!ts) return "never";
  const s = Math.max(0, Math.round((now - new Date(ts).getTime()) / 1000));
  if (s < 45) return "just now";
  const m = Math.round(s / 60);
  if (m < 60) return `${m}m ago`;
  const h = Math.round(m / 60);
  if (h < 24) return `${h}h ago`;
  const d = Math.round(h / 24);
  return `${d}d ago`;
}

/** Compact duration between an ISO time and now: "40s", "12m", "1h 04m", "3d". */
export function since(ts: string | null, now = Date.now()): string {
  if (!ts) return "–";
  const s = Math.max(0, Math.round((now - new Date(ts).getTime()) / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h ${String(m % 60).padStart(2, "0")}m`;
  return `${Math.floor(h / 24)}d`;
}

export function usd(n: number | null | undefined, digits = 2): string {
  if (n === null || n === undefined) return "–";
  return `$${n.toLocaleString("en-US", { minimumFractionDigits: digits, maximumFractionDigits: digits })}`;
}

export function compact(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(n >= 10_000_000 ? 0 : 1)}M`;
  if (n >= 1_000) return `${(n / 1_000).toFixed(n >= 10_000 ? 0 : 1)}k`;
  return String(n);
}

export function pct(n: number | null): string {
  return n === null ? "–" : `${Math.round(n * 100)}%`;
}

/** Signed change between two values as "+14%" / "−8%"; null when prev is 0. */
export function delta(cur: number, prev: number): { text: string; dir: "up" | "down" | "flat" } | null {
  if (prev === 0) return null;
  const d = (cur - prev) / prev;
  const r = Math.round(d * 100);
  if (r === 0) return { text: "0%", dir: "flat" };
  return { text: `${r > 0 ? "+" : "−"}${Math.abs(r)}%`, dir: r > 0 ? "up" : "down" };
}

export function useNow(intervalMs = 30_000): number {
  const [n, setN] = useState(() => Date.now());
  useEffect(() => {
    const t = window.setInterval(() => setN(Date.now()), intervalMs);
    return () => window.clearInterval(t);
  }, [intervalMs]);
  return n;
}

export function useElementSize<T extends HTMLElement>(): [RefObject<T | null>, { w: number; h: number }] {
  const ref = useRef<T>(null);
  const [size, setSize] = useState({ w: 0, h: 0 });
  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    const ro = new ResizeObserver((entries) => {
      const r = entries[0]?.contentRect;
      if (r) setSize({ w: Math.round(r.width), h: Math.round(r.height) });
    });
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  return [ref, size];
}

export function cx(...parts: (string | false | null | undefined)[]): string {
  return parts.filter(Boolean).join(" ");
}

/**
 * The item's Start-at note, or null. An unreadable one holds the task (backlog.StartsLater), so the UI
 * says which it is: the server reads "2006-01-02 15:04".
 */
export function startAt(it: { notes: { key: string; text: string }[] }): { text: string; readable: boolean } | null {
  const text = it.notes.find((n) => n.key === "Start-at")?.text;
  if (!text) return null;
  const m = /^(\d{4})-(\d{2})-(\d{2}) (\d{1,2}):(\d{2})$/.exec(text);
  if (!m) return { text, readable: false };
  const [y = 0, mo = 0, d = 0, h = 0, min = 0] = m.slice(1).map(Number);
  const day = new Date(Date.UTC(y, mo - 1, d));
  return { text, readable: day.getUTCMonth() === mo - 1 && day.getUTCDate() === d && h < 24 && min < 60 };
}
