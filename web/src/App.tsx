import { useEffect, useRef, useState } from "react";
import { api, subscribeEvents, type ActivityEvent, type ConnectionState } from "./api";
import { ErrorBoundary } from "./components/ErrorBoundary";
import { Icon, Logo } from "./components/Icon";
import { LinkStatus } from "./components/Links";
import { QuickCapture } from "./components/QuickCapture";
import { href, invalidate, publishLive, useQuery, useRoute } from "./lib";
import { Agents } from "./views/Agents";
import { Ask } from "./views/Ask";
import { Board } from "./views/Board";
import { Brain } from "./views/Brain";
import { Costs } from "./views/Costs";
import { KnowledgeMap } from "./views/KnowledgeMap";
import { Models } from "./views/Models";
import { Projects } from "./views/Projects";
import { Routines } from "./views/Routines";
import { Autopilot } from "./views/Autopilot";
import { Plugins } from "./views/Plugins";
import { Settings } from "./views/Settings";
import { Setup } from "./views/Setup";
import { Timeline } from "./views/Timeline";
import { Today } from "./views/Today";
import { PHONE, sections } from "./nav";

function useLive() {
  const [state, setState] = useState<ConnectionState>("connecting");
  const [live, setLive] = useState<ActivityEvent[]>([]);
  useEffect(
    () =>
      subscribeEvents(
        (e) => {
          setLive((l) => [e, ...l.filter((x) => x.id !== e.id)].slice(0, 50));
          publishLive(e);
          invalidate();
        },
        setState,
      ),
    [],
  );
  return { state, live };
}

export function App() {
  const { route, params } = useRoute();
  const { state, live } = useLive();
  const overview = useQuery(() => api.overview(), []);
  const needs = useQuery(() => api.needsYou(), []);
  const n = needs.data;
  const waiting = n ? (n.waiting?.length ?? 0) + (n.reviews?.length ?? 0) + n.decisions.length + n.proposals.length + n.new_projects.length : 0;
  const activity = useQuery(() => api.activity(50), []);
  const projects = useQuery(() => api.knowledge(), []);
  // An older server has no /api/setup: no entry then.
  const setup = useQuery(() => api.setup().catch(() => null), []);
  // A satellite has no routines (the server runs them): the route answers 404 and the entry goes away.
  const routines = useQuery(() => api.routines().catch(() => null), []);
  const setupLeft = setup.data && !setup.data.complete ? setup.data.total - setup.data.done : 0;
  // Ask exists on the server role only (the local Baton answers 404).
  // Asked until it answers, so one failed request does not hide the chat until a reload.
  const [hasAsk, setHasAsk] = useState(false);
  useEffect(() => {
    let alive = true;
    let timer: number | undefined;
    const check = () => {
      api
        .ask()
        .then((t) => alive && setHasAsk(t !== null))
        .catch(() => {
          if (alive) timer = window.setTimeout(check, 5_000);
        });
    };
    check();
    return () => {
      alive = false;
      window.clearTimeout(timer);
    };
  }, []);
  const nav = sections((r) => (r === "ask" ? hasAsk || route === "ask" : r === "routines" ? !!routines.data || route === "routines" : r === "setup" ? !!setup.data || route === "setup" : true));
  const section = nav.find((s) => s.pages.some((p) => p.route === route));
  const label = section?.pages.find((p) => p.route === route)?.label ?? "";
  useEffect(() => {
    document.title = `${label} · Baton`;
  }, [label]);

  const [adding, setAdding] = useState(false);
  // the page More was opened on: moving to another page closes it
  const [moreOn, setMoreOn] = useState<string | null>(null);
  const more = moreOn === route;
  useEffect(() => {
    if (!more) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      setMoreOn(null);
      moreBtn.current?.focus();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [more]);
  const moreBtn = useRef<HTMLButtonElement>(null);
  // "/" opens New task from anywhere outside a field or an open dialog.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const t = e.target as HTMLElement | null;
      if (e.key !== "/" || e.metaKey || e.ctrlKey || e.altKey || !t) return;
      if (["INPUT", "TEXTAREA", "SELECT"].includes(t.tagName) || document.querySelector("dialog[open], [aria-modal='true']")) return;
      e.preventDefault();
      setAdding(true);
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  const fetched = activity.data?.events ?? [];
  const seen = new Set<number>();
  const events = [...live, ...fetched]
    .filter((e) => (seen.has(e.id) ? false : (seen.add(e.id), true)))
    .sort((a, b) => b.ts.localeCompare(a.ts));
  const fresh = new Set(live.slice(0, 3).map((e) => e.id));

  return (
    <div className="app">
      <a
        className="skip"
        href="#main"
        onClick={(e) => {
          e.preventDefault();
          document.getElementById("main")?.focus();
        }}
      >
        Skip to content
      </a>
      <nav className="rail" aria-label="Sections" data-more={more} data-route={route} onClick={(e) => (e.target as HTMLElement).closest("a") && setMoreOn(null)}>
        <a className="rail__logo" href={href("network")} aria-label="Baton home">
          <Logo size={28} />
          <span aria-hidden="true">Baton</span>
        </a>
        <button type="button" className="rail__new" onClick={() => setAdding(true)} data-testid="new-task" aria-label="New task" title="New task (press /)">
          <Icon name="plus" size={18} />
          <span aria-hidden="true">New task</span>
        </button>
        {nav.map((s) => {
          const badge = s.label === "Today" ? waiting : s.label === "Settings" ? setupLeft : 0;
          return (
            <a
              key={s.label}
              className="rail__link"
              href={href(s.pages[0]!.route)}
              data-extra={!PHONE.includes(s.label)}
              aria-current={s === section ? (s.pages.length === 1 ? "page" : "true") : undefined}
              aria-label={badge === 0 ? s.label : s.label === "Today" ? `Today, ${badge} need you` : `Settings, ${badge} setup steps left`}
            >
              <Icon name={s.icon} size={20} />
              <span className="rail__label" aria-hidden="true">
                {s.label}
              </span>
              {badge > 0 && (
                <span className="rail__badge" aria-hidden="true" data-testid={s.label === "Today" ? "nav-waiting" : "nav-setup"}>
                  {badge}
                </span>
              )}
            </a>
          );
        })}
        <button
          ref={moreBtn}
          type="button"
          className="rail__link rail__more"
          aria-expanded={more}
          data-current={!!section && !PHONE.includes(section.label)}
          onClick={() => setMoreOn(more ? null : route)}
        >
          <Icon name="settings" size={20} />
          <span className="rail__label">More</span>
        </button>
      </nav>

      <div className="main">
        <header className="topbar">
          {section && section.pages.length > 1 && (
            <nav className="tabs" aria-label={section.label}>
              {section.pages.map((p) => (
                <a key={p.route} href={href(p.route)} aria-current={route === p.route ? "page" : undefined}>
                  {p.label}
                </a>
              ))}
            </nav>
          )}
          <span className="spacer" />
          {setupLeft > 0 && route !== "setup" && (
            <a className="setup-chip" href={href("setup")} data-testid="setup-chip">
              Finish setup · {setupLeft} left
            </a>
          )}
          <LinkStatus />
          <div className="conn" data-state={state} role="status" title={state === "live" ? "Live updates connected" : state === "connecting" ? "Connecting" : "Offline, retrying"}>
            <span className="conn__dot" aria-hidden="true" />
            {state === "live" ? "Connected" : state === "connecting" ? "Connecting" : "Offline, retrying"}
          </div>
        </header>
        <main id="main" tabIndex={-1} className="main__view">
          <ErrorBoundary key={route}>
            {route === "ask" && <Ask />}
            {route === "network" && (
              <Today needs={needs} events={events} fresh={fresh} state={state} loading={activity.loading} />
            )}
            {route === "projects" && <Projects />}
            {route === "agents" && <Agents />}
            {route === "board" && <Board params={params} />}
            {route === "timeline" && <Timeline />}
            {route === "costs" && <Costs />}
            {route === "brain" && <Brain />}
            {route === "map" && <KnowledgeMap />}
            {route === "models" && <Models />}
            {route === "routines" && <Routines />}
            {route === "autopilot" && <Autopilot />}
            {route === "plugins" && <Plugins />}
            {route === "settings" && <Settings params={params} />}
            {route === "setup" && <Setup />}
          </ErrorBoundary>
        </main>
      </div>
      <QuickCapture open={adding} onClose={() => setAdding(false)} projects={projects.data?.projects ?? []} recent={overview.data?.projects[0]?.id} />
    </div>
  );
}
