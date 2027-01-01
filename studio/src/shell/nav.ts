import type { LucideIcon } from "lucide-react";
import {
  Activity,
  BarChart3,
  BookOpen,
  Bot,
  Box,
  Building2,
  Code2,
  FlaskConical,
  GitBranch,
  Home,
  Inbox,
  Kanban,
  MessagesSquare,
  Plug,
  Radio,
  ScrollText,
  Server,
  Settings,
  Users,
} from "lucide-react";
import type { Role } from "@yaaf-ai/react";

export interface NavItem {
  to: string;
  label: string;
  icon: LucideIcon;
  /** Keyboard chord after "g", e.g. "a" for g then a. */
  key?: string;
  testId: string;
  minRole?: Role;
  /** Shows how many approvals wait, next to the label. */
  count?: "approvals";
}

export interface NavSection {
  label?: string;
  items: NavItem[];
}

export const NAV: NavSection[] = [
  {
    items: [
      { to: "/", label: "Home", icon: Home, key: "h", testId: "nav-home" },
      { to: "/approvals", label: "Approvals", icon: Inbox, key: "p", testId: "nav-approvals", minRole: "developer", count: "approvals" },
      { to: "/work", label: "Work", icon: Kanban, key: "w", testId: "nav-work" },
    ],
  },
  {
    label: "Build",
    items: [
      { to: "/agents", label: "Agents", icon: Bot, key: "a", testId: "nav-agents" },
      { to: "/evals", label: "Evals", icon: FlaskConical, key: "v", testId: "nav-evals" },
      { to: "/knowledge", label: "Knowledge", icon: BookOpen, key: "n", testId: "nav-knowledge" },
      { to: "/integrations", label: "Integrations", icon: Plug, key: "i", testId: "nav-integrations" },
      { to: "/sandboxes", label: "Sandboxes", icon: Box, key: "b", testId: "nav-sandboxes" },
    ],
  },
  {
    label: "Ship",
    items: [
      { to: "/environments", label: "Environments", icon: GitBranch, key: "e", testId: "nav-environments" },
      { to: "/channels", label: "Channels", icon: Radio, key: "c", testId: "nav-channels" },
      { to: "/developers", label: "Developers", icon: Code2, key: "d", testId: "nav-developers" },
    ],
  },
  {
    label: "Observe",
    items: [
      { to: "/threads", label: "Threads", icon: MessagesSquare, key: "t", testId: "nav-threads" },
      { to: "/runs", label: "Runs & traces", icon: Activity, key: "r", testId: "nav-runs" },
      { to: "/usage", label: "Usage & cost", icon: BarChart3, key: "u", testId: "nav-usage" },
      { to: "/accounts", label: "Customer accounts", icon: Building2, key: "k", testId: "nav-accounts" },
    ],
  },
  {
    label: "Admin",
    items: [
      { to: "/members", label: "Members & roles", icon: Users, key: "m", testId: "nav-members" },
      { to: "/audit", label: "Audit log", icon: ScrollText, key: "l", testId: "nav-audit", minRole: "admin" },
      { to: "/fleet", label: "Fleet", icon: Server, key: "f", testId: "nav-fleet" },
      { to: "/settings", label: "Settings", icon: Settings, key: "s", testId: "nav-settings" },
    ],
  },
];

export const ALL_NAV_ITEMS: NavItem[] = NAV.flatMap((s) => s.items);
