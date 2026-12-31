/** Bump WHATS_NEW_ID when the list changes so the unread dot shows again. */
export const WHATS_NEW_ID = "2026-12i";

export const WHATS_NEW: { title: string; body: string }[] = [
  {
    title: "Setup assistant",
    body: "On New agent, pick Describe what you need and say what your agents are for. The assistant writes them, shows what it would create and asks before it applies anything. It works with your own access and needs a model key.",
  },
  {
    title: "Templates that set up more than one thing",
    body: "New agent now offers three templates: a support assistant, an operations copilot for Slack and a scheduled reporter. Answer a few questions and Studio creates the agents, their tool servers and schedules, and says which connections are still missing.",
  },
  {
    title: "Approvals in a Slack channel",
    body: "Under Channels, name a Slack channel for approvals. Runs that weren't started from Slack post their waiting tool calls there, with Approve and Reject buttons.",
  },
  {
    title: "Known tool servers",
    body: "When you add a tool server under Integrations, pick GitHub, Linear or Stripe to have its address and sign-in filled in. Studio says which OAuth app or secret is still missing.",
  },
  {
    title: "One account for the whole workspace",
    body: "Under Integrations, an admin can connect a workspace account at an OAuth provider. Tool servers set to use it are called with that account, and end users aren't asked to sign in.",
  },
  {
    title: "Agents that work in Git repositories",
    body: "Add Git access under Integrations, then name repositories in an agent's settings. The agent clones them, runs your tests and pushes branches that you allow. It never gets the credential.",
  },
  {
    title: "Approvals in one place",
    body: "The Approvals page lists every tool call that waits for a person, also from schedules and background runs. The sidebar shows how many wait.",
  },
  {
    title: "Your draft is safe when someone else publishes",
    body: "If a newer version is published while you have unsaved changes, Studio keeps your draft and lets you choose to keep editing or load the new version.",
  },
  {
    title: "Test your draft before publishing",
    body: "The test panel runs your unsaved harness and model, and shows whether you're testing the draft or a published version. Conversations start when you send the first message.",
  },
  {
    title: "Safer production deploys",
    body: "Promotions need a release note, and production asks you to type the agent's name to confirm.",
  },
  {
    title: "Readable diffs",
    body: "Publishing and deploying show which fields changed, with a text diff of the instructions. Every version has its own link.",
  },
  {
    title: "Run waterfall",
    body: "Run details show a timeline of model output, tool calls and approvals.",
  },
  {
    title: "Grid view, filters and exports",
    body: "Filter agents by harness and environment, switch to a grid, and export usage as CSV.",
  },
];
