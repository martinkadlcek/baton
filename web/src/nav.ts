import type { IconName } from "./components/Icon";
import type { Route } from "./lib";

export interface Section {
  label: string;
  icon: IconName;
  /** the pages of this section; the first one that exists opens it */
  pages: { route: Route; label: string }[];
}

/** Every page of Baton, in sections. One page: a plain entry. More: tabs at the top of the section. */
export const SECTIONS: Section[] = [
  { label: "Today", icon: "today", pages: [{ route: "network", label: "Today" }] },
  { label: "Ask", icon: "ask", pages: [{ route: "ask", label: "Ask" }] },
  { label: "Tasks", icon: "board", pages: [{ route: "board", label: "Tasks" }] },
  { label: "Projects", icon: "projects", pages: [{ route: "projects", label: "Projects" }] },
  {
    label: "Activity",
    icon: "timeline",
    pages: [
      { route: "agents", label: "Agents" },
      { route: "timeline", label: "Timeline" },
      { route: "costs", label: "Costs" },
    ],
  },
  {
    label: "Automation",
    icon: "spark",
    pages: [
      { route: "autopilot", label: "Autopilot" },
      { route: "routines", label: "Routines" },
    ],
  },
  {
    label: "Knowledge",
    icon: "brain",
    pages: [
      { route: "brain", label: "Brain" },
      { route: "map", label: "Map" },
    ],
  },
  {
    label: "Settings",
    icon: "settings",
    pages: [
      { route: "settings", label: "General" },
      { route: "models", label: "Models" },
      { route: "plugins", label: "Plugins" },
      { route: "setup", label: "Setup" },
    ],
  },
];

/** Sections the phone bar shows itself; the rest sit behind More. */
export const PHONE = ["Today", "Ask", "Tasks", "Projects"];

export function sections(has: (r: Route) => boolean): Section[] {
  return SECTIONS.map((s) => ({ ...s, pages: s.pages.filter((p) => has(p.route)) })).filter((s) => s.pages.length > 0);
}
