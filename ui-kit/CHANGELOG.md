# Changelog: @yaaf-ai/react

## Unreleased

- `Bundle.triggers` starts a bundle's agent on a signed webhook or on GitHub events. A plan's
  steps have the kind `trigger`, and `BundleStepFacts` says what starts it.
- An agent can leave its approvals to your team: `policies.approvals.approvers: "staff"`.
  `<YaafChat>` with an end-user token then shows that the call waits for the team, without
  Approve and Reject. `<ApprovalCard waitsForTeam>` does the same in your own layout, and
  `PendingApprovalState.approvers` says when it applies.
- `<YaafChat actions={...}>` and a fifth argument of `useYaafChat` run in-app actions:
  functions of your page that the agent calls as tools, by the names in the agent's
  `tools.appActions`. New type `ActionHandler`.
- `YaafClient.applyBundle(bundle, { answers, runtime, dryRun })` creates or updates the agents,
  tool servers and schedules a bundle describes, and `listBundles()` lists what the
  workspace has applied. `listBundleTemplates()` lists the bundles that come with yaaf.
  New types `Bundle`, `BundleStep`, `BundleStepFacts`,
  `BundleApplyResult` and `AppliedBundle`.
- `ToolPolicyRule` has a `command`, which limits a rule for the shell to some commands. `simulateToolPolicy` takes a `command` to try.
- `AgentSpec.tools.builtIn` has `webFetch`, which lets an agent read web pages.
- `YaafClient.listTriggers()`, `createTrigger()`, `updateTrigger()`, `deleteTrigger()`,
  `renewTriggerSecret()` and `testTrigger()` manage what starts an agent when another
  service sends an event. New types `AgentTrigger`, `AgentTriggerInput`,
  `TriggerCondition` and `TriggerDelivery`.
- A trigger with the source `github` starts an agent on a GitHub App's events.
  `YaafClient.getGitHubAppEvents()` and `setGitHubAppEvents()` have the app send them.
  New types `GitHubTrigger` and `GitHubAppEvents`.
- `YaafClient.listCollections()`, `createCollection()`, `createKnowledgeSource()`, `putDocument()`,
  `searchCollection()` and others manage the documents that agents can search, and
  `AgentSpec.tools.builtIn.knowledge` names an agent's collections. New types `KnowledgeCollection`,
  `KnowledgeSource`, `KnowledgeDocument`, `KnowledgeHit` and `KnowledgeUsage`.
- A knowledge source can take its documents from a Git repository or web pages.
  `YaafClient.refreshKnowledgeSource()` looks for changes now. New types `KnowledgeSourceInput`,
  `KnowledgeGitOrigin` and `KnowledgeSync`.
- `YaafClient.startWork()`, `listWork()`, `getWork()`, `setWorkLimits()`, `sendWorkMessage()`,
  `finishWork()` and `cancelWork()` manage work that a lead agent splits into tasks for other
  agents. New types `Work`, `WorkInput`, `WorkLimits`, `WorkStatus`, `WorkStep` and `WorkTask`.
- `AgentTrigger.work` has events start pieces of work instead of single runs. New type `WorkTrigger`.
- `AgentSpec.policies` has `checks`, the commands that show whether an agent did its task right.

## 0.2.0-alpha.5

- `YaafClient.setSlackApprovalsChannel(channelId)` chooses the Slack channel that hears
  about tool calls waiting for a person. `ChannelStatus.approvalsChannel` shows it.
- `MCPServerSpec.auth.type` can be `"workspace-oauth"`: the server is called with one
  account that an admin connected for the whole workspace.
- `YaafClient.listMCPGallery()` lists known tool servers with their address and
  sign-in, as `MCPGalleryEntry[]`.
- `YaafClient.listWorkspaceConnections()`, `connectWorkspaceAccount(provider, scopes?)`
  and `disconnectWorkspaceAccount(provider)`. New type `WorkspaceConnection`.
- `YaafClient.listGitAccess()`, `saveGitAccess()`, `deleteGitAccess()` and `testGitAccess()`
  manage the workspace's credentials for Git hosts. Agent specs can have
  `runtime.repositories`. New types `GitAccess`, `GitAccessInput` and `GitRepository`.
- `YaafClient.listApprovals()` lists the tool calls that wait for a person in the
  workspace, as `WaitingApproval[]`.
- `<YaafChat>` and the widget show a **Stop** button while the agent works. It ends
  the run and keeps what the agent had written. The turn then reads "Stopped".
- `useYaafChat()` returns `stop()` and `working`.
- `YaafClient.cancelRun(runId)`. `RunRecord.status` and `TurnStatus` can be
  `"cancelled"`, and `"run.cancelled"` is a webhook event type.
- `YaafClient.sendRunMessage(runId, content)` tells an agent something while it works,
  if the agent has `runtime.longRunning`. `RunRecord.longRunning` says which runs do.

## 0.2.0-alpha.4

- **Changed default:** `<YaafChat>` and the widget no longer show the harness and
  model of each turn, harness switches, tokens, timings or the connection state.
  Pass `showRunDetails` to `<YaafChat>` to show them again.
- The default composer placeholder is "Message" and the `agentName`, or "Write a
  message" without one.
- `YaafClient` manages customer accounts: `listAccounts()`, `getAccount()`,
  `updateAccount()`, `deleteAccount()` and `deleteEndUser()`. New types
  `CustomerAccount` and `AccountLimits`.
- `accountId` on `ThreadRecord` and `RunRecord`, and as a filter for
  `queryThreads()`, `queryRuns()` and `getUsageTimeseries()`, which can also
  group by `account`. `Workspace` has `accountLimits`.
- `MCPServerSpec.auth.sendIdentity`.
- `YaafClient.getOAuthProviders()` returns the workspace's OAuth apps and the
  redirect URL to register them with. `registerOAuthProvider()` takes
  `tokenAuth`, and listed apps have `tokenAuth` and `shared`.
- `YaafClient` manages where a workspace sends its traces: `getTraceExport()`,
  `updateTraceExport()`, `deleteTraceExport()` and `testTraceExport()`. New type
  `TraceExport`.

## 0.2.0-alpha.3

- `useYaafChat`, `<YaafChat>` and the widget now run on the new package
  [`@yaaf-ai/client`](https://github.com/kimayatech/yaaf/tree/main/clients/js),
  which is a dependency. Props, exports and what the hook returns are the same.
  Turns also have `messageId`, `userText`, `userFiles` and `actions`.
  **Type change:** code that builds `ChatTurn` objects, such as test data, must
  add the last three.
- A message is sent again if yaaf is briefly unreachable, and never runs twice.
- The stream closes while the page is hidden and nothing runs, and reopens when
  the user comes back.
- New type `AppActionSpec`, and `AgentSpec.tools.appActions`.
- New default status colors, mixed to sit next to the indigo accent:
  `--yaaf-success` is pine, `--yaaf-warning` is ochre, `--yaaf-danger` is
  garnet and `--yaaf-info` is steel. All pass 4.5:1 as text in both themes. The
  token names are the same, so your own overrides still apply.
- New tokens `--yaaf-env-production` and `--yaaf-env-staging`, each with a
  `-subtle` fill.
- **Removed primitives:** `--yaaf-emerald-*`, `--yaaf-amber-*`, `--yaaf-red-*`
  and `--yaaf-sky-*`. If your CSS reads them, use the semantic tokens instead.

## 0.2.0-alpha.2

- `YaafClient` manages an organization's own single sign-on: `getOrgSSO()`,
  `updateOrgSSO()`, `addOrgDomain()`, `verifyOrgDomain()`, `removeOrgDomain()`,
  `createOrgSCIMToken()` and `revokeOrgSCIMToken()`. New types `OrgSSOConfig`
  and `OrgDomain`.
- `YaafClient.ssoStartUrl()` takes an email address, to sign in with the
  identity provider of that person's organization.
- `YaafClient.disconnectChannel()` removes a workspace's Slack or Teams app.
  `ChannelStatus` has `webhookPath` and `tenantId`.
- `Member.status` includes `"suspended"` and `Member.source` includes
  `"scim"`. **Type change:** code that handles every value must add them.

## 0.2.0-alpha.1

- `suggestedPrompts` is empty by default. `<YaafChat>` used to show four demo
  prompts to your users unless you passed your own.
- The empty chat, the account connection card and tool rule messages use
  plainer wording.
- `YaafClient.listInvitations()` and `answerInvitation()`, the `Invitation`
  type, and `Me.isOrgAdmin` and `Me.invitations`, for people invited to a
  workspace.
- The package is now `@yaaf-ai/react` (it was `@yaaf/react`, which was never
  published). Exports are unchanged; update the import paths.
- Passing a fresh `token` no longer clears the chat: `useYaafChat` keeps the
  transcript and resumes the stream after the last event it has. The
  transcript resets only when `baseUrl` or `threadId` changes.
- `YaafClient.subscribeThread()` takes `{ afterSeq }` to resume a stream.
  With a token or API key it reads the stream over `fetch`, so the credential
  goes in a header instead of the URL.
- End-user tokens are sent as `Authorization: Bearer`; API keys still go in
  `X-Yaaf-API-Key`.
- Path parameters in `sendMessage`, `resolveApproval` and
  `updateChannelRoutes` are URL-encoded.
- `exports["."]` lists `types` first, so TypeScript resolves the
  declarations under every `moduleResolution` setting.
- `YaafClient.listModels()` returns each harness with its suggested models,
  default model and whether it can run now (`GET /v1/models`). New type
  `HarnessCatalogEntry`.
- `HarnessName` includes `"demo"`, the keyless demo harness, with a neutral
  identity colour. **Type change:** code that declares an exhaustive
  `Record<HarnessName, …>` must add a `demo` entry.
- A failed turn shows the control plane's next-step hint under the error
  (`run.failed` `payload.hint`), as `ChatTurn.errorHint`.
- `YaafChat` takes a `token` prop (and `useYaafChat` a fourth `token`
  argument): the end-user token your server mints, so the chat works against a
  control plane that enforces authentication.
- `ConnectionState` adds `"closed"` for a stream the server rejected (for
  example an expired token); `YaafChat` shows a banner for it.
- `react` and `react-dom` are now peer dependencies (`^18.2 || ^19`), so the
  host app's React is used.

## Earlier 0.2.0 development (not published)

0.2.0 fixes the breaking changes that the Phase 0 redesign (commit `93459bd`,
still versioned 0.1.0) introduced for host apps. It also adds the missing
primitives layer, contrast and focus fixes, and new components. Every
component, prop and CSS variable name exported by 0.1 still works.

### Fixed: breaking changes for host apps

- **Default theme is dark again.** `<YaafChat>` defaulted to `theme="light"`
  after the redesign. It now defaults to `"dark"`, as in 0.1. Light is opt-in
  with `theme="light"`. The new `theme="system"` follows the user's OS or
  browser preference (`prefers-color-scheme`).
- **Host overrides of 0.1 variable names work again.** In the redesign, 0.1
  names such as `--yaaf-accent-rose` were aliases that *read* the new tokens,
  so a host that set them changed nothing. The renamed semantic tokens now
  *fall back* to the 0.1 name first:

  ```css
  --yaaf-accent: var(--yaaf-accent-rose, var(--yaaf-accent-violet, <default>));
  ```

  A host that sets a 0.1 name re-themes the kit again. The name can be set on
  an ancestor, on `.yaaf-root`, or through the `tokens` prop. Mapping:

  | 0.1 name (still accepted)                         | 0.2 token                              |
  | ------------------------------------------------- | -------------------------------------- |
  | `--yaaf-bg-elevated`                              | `--yaaf-bg-subtle`                     |
  | `--yaaf-bg-overlay`                               | `--yaaf-bg-muted`                      |
  | `--yaaf-accent-rose`, then `--yaaf-accent-violet` | `--yaaf-accent`                        |
  | `--yaaf-accent-rose-soft`, then `-violet-soft`    | `--yaaf-accent-subtle`                 |
  | `--yaaf-accent-rose-ink`                          | `--yaaf-accent-on`                     |
  | `--yaaf-accent-violet`                            | `--yaaf-focus-ring`                    |
  | `--yaaf-accent-jade` / `-jade-soft` / `-jade-ink` | `--yaaf-success` / `-subtle` / `-on`   |
  | `--yaaf-accent-amber` / `-amber-soft`             | `--yaaf-warning` / `-subtle`           |
  | `--yaaf-accent-coral` / `-coral-soft`             | `--yaaf-danger` / `-subtle`            |
  | `--yaaf-font-display`                             | `--yaaf-font-heading`                  |

  Inside `.yaaf-root`, host CSS can still *read* the 0.1 names. They resolve to
  the current value, including any override. The kit declares them only on
  descendants that are not theme roots, so the fallbacks never form a `var()`
  cycle. The 0.1 names will be removed in 0.3.

### Changed: token scoping

- `tokens.css` no longer declares anything on `:root`, and no longer forces
  `color-scheme: light` on the host page. Tokens apply only to:
  - `.yaaf-root`, the kit's own root. A bare `.yaaf-root` is dark, as in 0.1.
  - any element with `data-yaaf-theme="dark" | "light" | "system"`.
    `color-scheme` is set on that element only.
- **App-wide tokens (opt-in):** put `data-yaaf-theme` on `<html>`. This is what
  yaaf Studio already does. There is no separate global stylesheet: the
  attribute is the opt-in.
- `<YaafTheme theme="..." tokens={...}>` is new. It scopes the tokens to a
  subtree, for kit components used outside `<YaafChat>`.

### Added: primitives layer and shadows

- Raw palette variables, for example `--yaaf-slate-500`, `--yaaf-indigo-600`,
  `--yaaf-red-700`, plus translucent ones such as `--yaaf-slate-400-a20`.
  Semantic tokens reference them, and components reference only semantic
  tokens. A few slate steps are yaaf-specific (75, 350, 425, 450, 525, 550,
  950, 975) and were picked to hit contrast targets.
- Two shadows: `--yaaf-shadow-sm` for resting raised surfaces, and
  `--yaaf-shadow-overlay` for anything floating (popovers, menus, dialogs,
  toasts). `--yaaf-shadow-popover` stays as an alias of `--yaaf-shadow-overlay`.

### Fixed: contrast (WCAG AA: 4.5:1 text, 3:1 UI boundaries)

New tokens:

- `--yaaf-text-subtle`: the quietest *readable* text. Use it for placeholders,
  hints and secondary metadata. `--yaaf-text-disabled` is now only for
  disabled controls, never for content.
- `--yaaf-border-input`: the boundary of a form control (input, select,
  checkbox, radio). It is at least 3:1 against the surface.
  `--yaaf-border-default` stays a decorative divider.
- `--yaaf-danger-solid`, `--yaaf-danger-solid-hover`, `--yaaf-danger-on`: the
  background, hover and text of filled destructive buttons. `--yaaf-danger` is
  a text or icon colour. In dark mode it is too light to carry white text
  (2.77:1, and 1.90:1 on hover).
- `--yaaf-success-on`: text on a `--yaaf-success` fill.

Changed values:

| Token                   | Theme | 0.1.x     | 0.2.0     |
| ----------------------- | ----- | --------- | --------- |
| `--yaaf-text-muted`     | light | `#64748b` | `#556274` |
| `--yaaf-text-muted`     | dark  | `#94a3b8` | `#a3b0c2` |
| `--yaaf-danger`         | light | `#dc2626` | `#b91c1c` |
| `--yaaf-danger-hover`   | light | `#b91c1c` | `#991b1b` |

Computed ratios. Translucent backgrounds are composited over the surface
colour. Script: WCAG 2.x relative luminance, run with `node`.

**Light**

| Pair                                     | Colours               | Ratio   | Target |
| ---------------------------------------- | --------------------- | ------- | ------ |
| text-muted on surface                    | `#556274` / `#ffffff` | 6.20:1  | 4.5    |
| text-muted on canvas                     | `#556274` / `#f8fafc` | 5.93:1  | 4.5    |
| text-muted on bg-subtle (was 4.34)       | `#556274` / `#f1f5f9` | 5.66:1  | 4.5    |
| text-muted on bg-muted                   | `#556274` / `#e2e8f0` | 5.03:1  | 4.5    |
| text-subtle on surface                   | `#5e6b7e` / `#ffffff` | 5.41:1  | 4.5    |
| text-subtle on canvas                    | `#5e6b7e` / `#f8fafc` | 5.17:1  | 4.5    |
| text-subtle on bg-subtle                 | `#5e6b7e` / `#f1f5f9` | 4.94:1  | 4.5    |
| danger on danger-subtle (was 4.41)       | `#b91c1c` / `#fef2f2` | 5.91:1  | 4.5    |
| danger on surface                        | `#b91c1c` / `#ffffff` | 6.47:1  | 4.5    |
| danger-on on danger-solid                | `#ffffff` / `#dc2626` | 4.83:1  | 4.5    |
| danger-on on danger-solid-hover          | `#ffffff` / `#b91c1c` | 6.47:1  | 4.5    |
| accent-on on accent                      | `#ffffff` / `#4f46e5` | 6.29:1  | 4.5    |
| accent-text on accent-subtle             | `#4338ca` / `#eef2ff` | 7.07:1  | 4.5    |
| success on success-subtle                | `#047857` / `#ecfdf5` | 5.21:1  | 4.5    |
| success-on on success                    | `#ffffff` / `#047857` | 5.48:1  | 4.5    |
| warning on warning-subtle                | `#b45309` / `#fffbeb` | 4.84:1  | 4.5    |
| info on info-subtle                      | `#0369a1` / `#f0f9ff` | 5.57:1  | 4.5    |
| border-input vs surface (was 1.23)       | `#828da0` / `#ffffff` | 3.35:1  | 3      |
| border-input vs canvas                   | `#828da0` / `#f8fafc` | 3.20:1  | 3      |
| border-input vs bg-subtle                | `#828da0` / `#f1f5f9` | 3.06:1  | 3      |
| focus-ring vs surface                    | `#6366f1` / `#ffffff` | 4.47:1  | 3      |
| focus-ring vs bg-subtle                  | `#6366f1` / `#f1f5f9` | 4.08:1  | 3      |
| text-disabled on surface (disabled only) | `#94a3b8` / `#ffffff` | 2.56:1  | exempt |

**Dark**

| Pair                                            | Colours                     | Ratio  | Target |
| ----------------------------------------------- | --------------------------- | ------ | ------ |
| text-muted on surface                           | `#a3b0c2` / `#0f172a`       | 8.12:1 | 4.5    |
| text-muted on bg-subtle                         | `#a3b0c2` / `#1e293b`       | 6.65:1 | 4.5    |
| text-muted on bg-muted (was 4.04)               | `#a3b0c2` / `#334155`       | 4.71:1 | 4.5    |
| text-subtle on surface                          | `#8794a9` / `#0f172a`       | 5.81:1 | 4.5    |
| text-subtle on canvas                           | `#8794a9` / `#0b1120`       | 6.13:1 | 4.5    |
| text-subtle on bg-subtle                        | `#8794a9` / `#1e293b`       | 4.76:1 | 4.5    |
| danger-on on danger-solid (white on `#f87171` was 2.77) | `#ffffff` / `#b91c1c` | 6.47:1 | 4.5 |
| danger-on on danger-solid-hover (was 1.90)      | `#ffffff` / `#dc2626`       | 4.83:1 | 4.5    |
| danger on danger-subtle                         | `#f87171` / 12% `#f87171`   | 5.52:1 | 4.5    |
| accent-on on accent                             | `#0b0b1a` / `#818cf8`       | 6.54:1 | 4.5    |
| accent-text on accent-subtle                    | `#a5b4fc` / `#1e1b4b`       | 8.02:1 | 4.5    |
| success-on on success                           | `#0f172a` / `#34d399`       | 9.29:1 | 4.5    |
| warning on warning-subtle                       | `#fbbf24` / 12% `#fbbf24`   | 8.47:1 | 4.5    |
| info on info-subtle                             | `#38bdf8` / 12% `#38bdf8`   | 6.74:1 | 4.5    |
| border-input vs surface (border-default was 1.41) | `#64748b` / `#0f172a`     | 3.75:1 | 3      |
| border-input vs bg-subtle                       | `#64748b` / `#1e293b`       | 3.07:1 | 3      |
| focus-ring vs surface                           | `#818cf8` / `#0f172a`       | 5.98:1 | 3      |
| focus-ring vs bg-subtle                         | `#818cf8` / `#1e293b`       | 4.90:1 | 3      |
| text-disabled on surface (disabled only)        | `#64748b` / `#0f172a`       | 3.75:1 | exempt |

`--yaaf-text-subtle` is not meant for `--yaaf-bg-muted`. There it is 4.39:1
in light and 3.37:1 in dark. Use `--yaaf-text-muted` on `bg-muted`.

### Fixed: focus

- Chat composer: a 2px `--yaaf-focus-ring` outline with a 2px offset while the
  textarea has keyboard focus (`:has(:focus-visible)`, with a `:focus-within`
  fallback). The approval-note input uses the kit-wide 2px / 2px
  `:focus-visible` ring.
- New tokens `--yaaf-focus-width` (2px) and `--yaaf-focus-offset` (2px).
- New opt-in utilities, usable outside `.yaaf-root`:
  - `.yaaf-focus-ring`: a 2px ring with a 2px offset on `:focus-visible`.
  - `.yaaf-focus-row`: for focusable table rows. Browsers do not paint `<tr>`
    outlines reliably, and a scrolling table wrapper clips an outward offset.
    This utility draws an inset 2px ring on the row's cells, plus an
    `--yaaf-accent-subtle` fill.

### Added: components

All are dependency-free and exported from the package root. Their styles are
in `styles/components.css`. `styles.css` imports that file, and it is also
available as `@yaaf-ai/react/components.css` (without tokens: also import
`@yaaf-ai/react/tokens.css`). Outside `<YaafChat>`, the components need a
`[data-yaaf-theme]` ancestor or `<YaafTheme>`.

- `RadioGroup`, `Radio`: native radio inputs, controlled or uncontrolled, with
  `label` and `description`.
- `Popover`: non-modal, with `trigger`, `open` / `defaultOpen` /
  `onOpenChange`, and `placement`. It closes on Escape, an outside
  pointer-down or focus leaving, and returns focus to the trigger. It renders
  in place (no portal), so it keeps the surrounding theme. An `overflow: hidden`
  ancestor can clip it.
- `JsonViewer`: a read-only, collapsible tree, with `defaultExpandDepth` and
  `rootLabel`. Circular references show as `[Circular]`.
- `Timeline`: items with `title`, `description`, `time` / `dateTime`, `tone`,
  `statusLabel` (screen-reader only) and `icon`.
- `ChartContainer`: header, legend, and loading / empty / error states around
  any chart. No chart library.
- `Resizable`: two panes with a draggable, keyboard-operable separator
  (arrows, Home, End). Built on pointer capture.
- `YaafTheme`: a theme scope (see above).
- `HARNESS_COLOR`, `HARNESS_COLOR_FALLBACK` and `harnessAccentColor` are now
  exported from the package root, from one source (`src/harness.ts`).

### Changed: internals

- `YaafChat`, `TurnCards` and `MarkdownRenderer` no longer use inline visual
  styles. They use classes and data attributes (`data-tone`,
  `data-yaaf-harness`) mapped to tokens. Class names and `data-testid`s used
  by 0.1 are unchanged.

### Migration notes for host apps

- **Relied on the 0.1 dark default:** nothing to do.
- **Want light:** pass `theme="light"`. To follow the OS, pass `theme="system"`.
- **Relied on the kit's tokens existing on `:root`** (only possible with the
  redesign build): add `data-yaaf-theme="light"` (or `dark`) to `<html>`, or
  wrap the area in `<YaafTheme>`.
- **Set 0.1 variable names:** they work again. Moving to the 0.2 names before
  0.3 is recommended.
- **Filled destructive buttons:** use `--yaaf-danger-solid` / `-solid-hover` /
  `-on` rather than `--yaaf-danger` plus white text.
- **Form-control borders:** use `--yaaf-border-input`.
- **Placeholder and hint text:** use `--yaaf-text-subtle`, not
  `--yaaf-text-disabled`.

### What yaaf Studio must change

Required to keep working:

1. `studio/package.json`: change `"@yaaf-ai/react": "0.1.0"` to
   `"@yaaf-ai/react": "0.2.0"`. Then regenerate `package-lock.json` with
   `npm install` at the repo root. The lockfile records the `ui-kit`
   workspace as `0.1.0`. If the lockfile is not regenerated, `npm ci` rejects
   it as out of sync, and an exact `0.1.0` range no longer matches the
   workspace.

Nothing else is required:

- Studio sets `data-yaaf-theme` on `<html>`, both in `index.html` and in
  `theme.tsx`, so the scoped tokens still apply app-wide.
- Studio always passes `theme` to `<YaafChat>`, so the restored dark default
  does not affect it.
- Studio uses no 0.1 variable names.

Visible differences in Studio:

- Light muted text and light danger are darker.
- Dark muted text is lighter.
- `shadow-popover` is now the single overlay shadow.

Recommended follow-ups in `studio/src/ui`, to pick up the new tokens. Exact
edits are in the hand-off notes for the `kit-fixes` branch:

- `Button` danger variant: use the solid danger tokens.
- `Input`, `Combobox`, `Checkbox`: use the `border-input` boundary, a
  2px / 2px focus ring, and subtle placeholders.
- `DataTable`: use `.yaaf-focus-row` for row focus, and add the opt-in filter
  and selection.
- `Badge` and `lib/format.ts`: import `HARNESS_COLOR` from `@yaaf-ai/react`.
