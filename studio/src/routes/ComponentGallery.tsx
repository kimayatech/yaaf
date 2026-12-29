import React, { useState } from "react";
import { Link } from "@tanstack/react-router";
import {
  ArrowLeft,
  Bot,
  Copy,
  Moon,
  MoreHorizontal,
  Pencil,
  Plus,
  Rocket,
  Search,
  Sun,
  Trash2,
  Upload,
} from "lucide-react";
import { useTheme } from "../theme";
import {
  Badge,
  EnvBadge,
  Button,
  Dialog,
  DialogClose,
  DialogContent,
  DialogTrigger,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  EmptyState,
  Field,
  HarnessBadge,
  IconButton,
  Input,
  Kbd,
  Select,
  Skeleton,
  TabCount,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
  Textarea,
  Tooltip,
  useToast,
} from "../ui";

const Section: React.FC<{ id: string; title: string; description?: string; children: React.ReactNode }> = ({
  id,
  title,
  description,
  children,
}) => (
  <section id={id} className="scroll-mt-20 border-b border-line-subtle py-10 first:pt-6">
    <div className="mb-5 flex flex-col gap-1">
      <h2 className="text-lg font-semibold tracking-tight text-fg">{title}</h2>
      {description ? <p className="max-w-2xl text-[13px] text-fg-secondary">{description}</p> : null}
    </div>
    {children}
  </section>
);

const Row: React.FC<{ label: string; children: React.ReactNode }> = ({ label, children }) => (
  <div className="flex flex-col gap-2 py-3 sm:flex-row sm:items-center sm:gap-6">
    <div className="w-32 shrink-0 text-xs font-medium text-fg-muted">{label}</div>
    <div className="flex flex-wrap items-center gap-2">{children}</div>
  </div>
);

const SWATCHES: { group: string; tokens: string[] }[] = [
  { group: "Surfaces", tokens: ["bg-canvas", "bg-surface", "bg-subtle", "bg-muted", "bg-inverse"] },
  { group: "Text", tokens: ["text-primary", "text-secondary", "text-muted", "text-disabled"] },
  { group: "Accent", tokens: ["accent", "accent-hover", "accent-subtle", "focus-ring"] },
  { group: "Status", tokens: ["success", "warning", "danger", "info"] },
  { group: "Environments", tokens: ["env-production", "env-production-subtle", "env-staging", "env-staging-subtle"] },
  { group: "Harness (data only)", tokens: ["harness-claude", "harness-openai", "harness-pi", "harness-adk"] },
];

const NAV = [
  ["colour", "Colour"],
  ["type", "Typography"],
  ["buttons", "Buttons"],
  ["forms", "Forms"],
  ["badges", "Badges"],
  ["tabs", "Tabs"],
  ["overlays", "Overlays"],
  ["feedback", "Feedback"],
] as const;

export const ComponentGallery: React.FC = () => {
  const { theme, toggle, preference, setPreference } = useTheme();
  const toast = useToast();
  const [env, setEnv] = useState("dev");

  return (
    <div className="h-full overflow-y-auto bg-canvas">
      <header className="sticky top-0 z-10 flex h-14 items-center justify-between border-b border-line bg-[var(--yaaf-bg-glass)] px-6 backdrop-blur">
        <div className="flex items-center gap-3">
          <Button asChild variant="ghost" size="sm">
            <Link to="/">
              <ArrowLeft />
              Studio
            </Link>
          </Button>
          <span className="h-4 w-px bg-line" />
          <span className="flex size-6 items-center justify-center rounded-sm bg-accent font-mono text-xs font-semibold text-on-accent">
            y
          </span>
          <h1 className="text-sm font-semibold text-fg">Design system</h1>
          <Badge tone="accent">Phase 0</Badge>
        </div>
        <IconButton
          label={theme === "dark" ? "Switch to light theme" : "Switch to dark theme"}
          icon={theme === "dark" ? <Sun /> : <Moon />}
          onClick={toggle}
          variant="secondary"
        />
      </header>

      <div className="mx-auto flex max-w-6xl gap-10 px-6">
        <nav aria-label="Sections" className="sticky top-14 hidden h-fit w-40 shrink-0 flex-col gap-0.5 py-8 md:flex">
          {NAV.map(([id, label]) => (
            <a
              key={id}
              href={`#${id}`}
              className="rounded-sm px-2 py-1.5 text-[13px] text-fg-secondary hover:bg-subtle hover:text-fg"
            >
              {label}
            </a>
          ))}
        </nav>

        <main className="min-w-0 flex-1 pb-24">
          <Section
            id="colour"
            title="Colour"
            description="Components use semantic tokens only, so light and dark are a token swap. Harness colours are reserved for data: badges, charts and trace lanes."
          >
            <div className="flex flex-col gap-6">
              {SWATCHES.map((g) => (
                <div key={g.group}>
                  <div className="mb-2 text-xs font-medium text-fg-muted">{g.group}</div>
                  <div className="grid grid-cols-2 gap-3 sm:grid-cols-5">
                    {g.tokens.map((t) => (
                      <div key={t} className="overflow-hidden rounded-md border border-line bg-surface">
                        <div className="h-12 border-b border-line-subtle" style={{ background: `var(--yaaf-${t})` }} />
                        <div className="px-2.5 py-2 font-mono text-[11px] text-fg-secondary">--yaaf-{t}</div>
                      </div>
                    ))}
                  </div>
                </div>
              ))}
            </div>
          </Section>

          <Section id="type" title="Typography" description="Inter for all UI text. JetBrains Mono only for ids, code and numbers that line up.">
            <div className="flex flex-col gap-3">
              <div className="text-[30px] font-semibold leading-tight tracking-tight text-fg">Agents 30 / semibold</div>
              <div className="text-2xl font-semibold tracking-tight text-fg">Page title 24 / semibold</div>
              <div className="text-xl font-semibold text-fg">Section title 20 / semibold</div>
              <div className="text-base font-semibold text-fg">Card title 16 / semibold</div>
              <div className="text-sm text-fg">Body 14. The control plane routes each run to the agent plane.</div>
              <div className="text-[13px] text-fg-secondary">Secondary 13. Used for descriptions, table cells and form controls.</div>
              <div className="text-xs text-fg-muted">Caption 12. Timestamps, hints and metadata.</div>
              <div className="font-mono text-[13px] text-fg">agt_ops_copilot · thr_372b4f3e · 12,480 tokens</div>
            </div>
          </Section>

          <Section id="buttons" title="Buttons" description="One primary action per view. Icon-only buttons always carry a label, shown as a tooltip.">
            <Row label="Variants">
              <Button variant="primary">
                <Upload />
                Publish version
              </Button>
              <Button variant="secondary">
                <Rocket />
                Promote
              </Button>
              <Button variant="ghost">Cancel</Button>
              <Button variant="danger">
                <Trash2 />
                Delete agent
              </Button>
              <Button variant="link">View docs</Button>
            </Row>
            <Row label="Sizes">
              <Button variant="primary" size="sm">
                Small
              </Button>
              <Button variant="primary">Medium</Button>
              <Button variant="primary" size="lg">
                Large
              </Button>
            </Row>
            <Row label="States">
              <Button variant="primary" loading>
                Publishing
              </Button>
              <Button variant="secondary" disabled>
                Disabled
              </Button>
            </Row>
            <Row label="Icon buttons">
              <IconButton label="New agent" icon={<Plus />} variant="secondary" shortcut="N" />
              <IconButton label="Copy id" icon={<Copy />} />
              <IconButton label="Edit" icon={<Pencil />} size="sm" />
            </Row>
          </Section>

          <Section id="forms" title="Forms">
            <div className="grid max-w-2xl gap-5 sm:grid-cols-2">
              <Field label="Agent name" htmlFor="g-name" hint="Lowercase letters, numbers and dashes.">
                <Input id="g-name" defaultValue="ops-copilot" />
              </Field>
              <Field label="Harness" htmlFor="g-harness">
                <Select id="g-harness" defaultValue="claude-agent-sdk">
                  <option value="claude-agent-sdk">Claude Agent SDK</option>
                  <option value="openai-agents-sdk">OpenAI Agents SDK</option>
                  <option value="pi">Pi (OSS models)</option>
                  <option value="antigravity-sdk">Antigravity SDK (Gemini)</option>
                </Select>
              </Field>
              <Field label="Search" htmlFor="g-search">
                <div className="relative">
                  <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-fg-muted" />
                  <Input id="g-search" placeholder="Filter agents…" className="pl-8" />
                </div>
              </Field>
              <Field label="Model" htmlFor="g-model" error="Model is not available for this harness.">
                <Input id="g-model" defaultValue="gpt-4.1" aria-invalid />
              </Field>
              <Field label="System instructions" htmlFor="g-sys" aside="89 chars" className="sm:col-span-2">
                <Textarea id="g-sys" defaultValue="You are yaaf ops-copilot. Help users manage GitHub and preserve context across harnesses." />
              </Field>
            </div>
          </Section>

          <Section id="badges" title="Badges">
            <Row label="Tones">
              <Badge>neutral</Badge>
              <Badge tone="accent">accent</Badge>
              <Badge tone="success" dot>
                online
              </Badge>
              <Badge tone="warning" dot>
                unsaved
              </Badge>
              <Badge tone="danger" dot>
                failed
              </Badge>
              <Badge tone="info">running</Badge>
              <Badge tone="outline">web</Badge>
            </Row>
            <Row label="Environments">
              <EnvBadge env="production" />
              <EnvBadge env="staging" />
              <EnvBadge env="dev">dev: v3</EnvBadge>
              <EnvBadge env="prod" empty>
                prod: —
              </EnvBadge>
            </Row>
            <Row label="Harness">
              <HarnessBadge harness="claude-agent-sdk" />
              <HarnessBadge harness="openai-agents-sdk" />
              <HarnessBadge harness="pi" />
              <HarnessBadge harness="antigravity-sdk" />
            </Row>
          </Section>

          <Section id="tabs" title="Tabs" description="Arrow keys move between tabs; Home and End jump to the ends.">
            <Tabs defaultValue="build" className="max-w-2xl">
              <TabsList>
                <TabsTrigger value="build">Build</TabsTrigger>
                <TabsTrigger value="test">Test</TabsTrigger>
                <TabsTrigger value="versions">
                  Versions <TabCount>4</TabCount>
                </TabsTrigger>
                <TabsTrigger value="deploy">Deploy</TabsTrigger>
              </TabsList>
              <TabsContent value="build" className="text-[13px] text-fg-secondary">
                Edit instructions, model, tools and policies.
              </TabsContent>
              <TabsContent value="test" className="text-[13px] text-fg-secondary">
                Chat with the draft and inspect the trace.
              </TabsContent>
              <TabsContent value="versions" className="text-[13px] text-fg-secondary">
                Compare and restore immutable versions.
              </TabsContent>
              <TabsContent value="deploy" className="text-[13px] text-fg-secondary">
                Promote a version from dev to prod.
              </TabsContent>
            </Tabs>
          </Section>

          <Section id="overlays" title="Overlays" description="Dialogs trap focus and close on Escape. Menus support typeahead and arrow keys.">
            <Row label="Dialog">
              <Dialog>
                <DialogTrigger asChild>
                  <Button variant="primary">
                    <Rocket />
                    Promote to prod…
                  </Button>
                </DialogTrigger>
                <DialogContent
                  title="Promote v4 to prod"
                  description="Prod currently runs v3. Users on Slack and Teams will get v4 on their next message."
                  footer={
                    <>
                      <DialogClose asChild>
                        <Button variant="ghost">Cancel</Button>
                      </DialogClose>
                      <DialogClose asChild>
                        <Button
                          variant="primary"
                          onClick={() => toast({ title: "Promoted v4 to prod", tone: "success", action: { label: "Undo", onClick: () => undefined } })}
                        >
                          Promote
                        </Button>
                      </DialogClose>
                    </>
                  }
                >
                  <Field label="Release note" htmlFor="g-note">
                    <Textarea id="g-note" placeholder="What changed and why" />
                  </Field>
                </DialogContent>
              </Dialog>
            </Row>
            <Row label="Dropdown menu">
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button variant="secondary" size="icon" aria-label="Agent actions">
                    <MoreHorizontal />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent>
                  <DropdownMenuLabel>ops-copilot</DropdownMenuLabel>
                  <DropdownMenuItem icon={<Pencil />} shortcut="R">
                    Rename
                  </DropdownMenuItem>
                  <DropdownMenuItem icon={<Copy />}>Duplicate</DropdownMenuItem>
                  <DropdownMenuSeparator />
                  <DropdownMenuLabel>Environment</DropdownMenuLabel>
                  <DropdownMenuRadioGroup value={env} onValueChange={setEnv}>
                    <DropdownMenuRadioItem value="dev">dev</DropdownMenuRadioItem>
                    <DropdownMenuRadioItem value="prod">prod</DropdownMenuRadioItem>
                  </DropdownMenuRadioGroup>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem icon={<Trash2 />} destructive>
                    Delete agent
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button variant="secondary">Theme: {preference}</Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent>
                  <DropdownMenuRadioGroup value={preference} onValueChange={(v) => setPreference(v as typeof preference)}>
                    <DropdownMenuRadioItem value="light">Light</DropdownMenuRadioItem>
                    <DropdownMenuRadioItem value="dark">Dark</DropdownMenuRadioItem>
                    <DropdownMenuRadioItem value="system">System</DropdownMenuRadioItem>
                  </DropdownMenuRadioGroup>
                </DropdownMenuContent>
              </DropdownMenu>
            </Row>
            <Row label="Tooltip">
              <Tooltip content="Search everything" shortcut="⌘K">
                <Button variant="secondary">
                  <Search />
                  Search
                  <Kbd>⌘K</Kbd>
                </Button>
              </Tooltip>
            </Row>
            <Row label="Toast">
              <Button onClick={() => toast({ title: "Published v5", description: "claude-agent-sdk · claude-sonnet-4-6", tone: "success" })}>
                Success
              </Button>
              <Button onClick={() => toast({ title: "Cluster byoc-gke-us-east is degraded", tone: "warning" })}>Warning</Button>
              <Button onClick={() => toast({ title: "Couldn't promote v5", description: "403: viewers can't promote versions.", tone: "danger" })}>
                Error
              </Button>
            </Row>
          </Section>

          <Section id="feedback" title="Loading and empty states">
            <div className="grid gap-4 sm:grid-cols-2">
              <div className="flex flex-col gap-3 rounded-md border border-line bg-surface p-4">
                <Skeleton className="h-4 w-1/3" />
                <Skeleton className="h-3 w-2/3" />
                <Skeleton className="h-3 w-1/2" />
                <Skeleton className="mt-2 h-8 w-24" />
              </div>
              <div className="rounded-md border border-line bg-surface">
                <EmptyState
                  icon={<Bot />}
                  title="No agents yet"
                  description="Agents bundle instructions, a model and tools. Start from a template or a blank spec."
                  action={
                    <Button variant="primary">
                      <Plus />
                      New agent
                    </Button>
                  }
                />
              </div>
            </div>
          </Section>
        </main>
      </div>
    </div>
  );
};
