import React from "react";
import { CheckCircle2, TriangleAlert } from "lucide-react";
import { useVertexSetup } from "../../api/hooks";
import { DOCS } from "../../shell/docs";
import { CopyButton } from "../../ui";

const ACCOUNT = /^([a-z0-9-]+)@([a-z0-9.-]+)\.iam\.gserviceaccount\.com$/;

/** The account in a pasted key, so the commands name the identity that will be used. */
function keyAccount(credentials: string): string | undefined {
  try {
    const email: unknown = (JSON.parse(credentials) as { client_email?: unknown }).client_email;
    return typeof email === "string" && ACCOUNT.test(email) ? email : undefined;
  } catch {
    return undefined;
  }
}

const Command: React.FC<{ children: string; testId?: string }> = ({ children, testId }) => (
  <div className="relative rounded-sm border border-line bg-canvas p-2.5">
    <div className="absolute right-1.5 top-1.5 rounded-xs bg-canvas">
      <CopyButton value={children} label="Copy command" />
    </div>
    <pre className="overflow-x-auto pr-8 font-mono text-xs leading-relaxed text-fg-secondary" data-testid={testId}>
      {children}
    </pre>
  </div>
);

const Step: React.FC<{ title: string; children: React.ReactNode }> = ({ title, children }) => (
  <li>
    <div className="flex min-w-0 flex-col gap-1.5">
      <span className="font-medium text-fg">{title}</span>
      {children}
    </div>
  </li>
);

/** What to prepare in Google Cloud before deploying to Agent Engine, with commands for the values in the form. */
export const VertexSetupSteps: React.FC<{
  projectId: string;
  region: string;
  /** Agents' account typed in the form; the suggested one when empty. */
  serviceAccount: string;
  credentials: string;
  /** yaaf creates the engine from an image, instead of using one deployed by hand. */
  creates: boolean;
}> = ({ projectId, region, serviceAccount, credentials, creates }) => {
  const setup = useVertexSetup(true);
  // Only values that are safe to paste into a shell go into the commands.
  const project = /^[a-z0-9][a-z0-9.:-]*$/.test(projectId) ? projectId : "MY_PROJECT";
  const place = /^[a-z0-9-]+$/.test(region) ? region : "us-central1";
  const agents = ACCOUNT.test(serviceAccount) ? serviceAccount : `yaaf-agents@${project}.iam.gserviceaccount.com`;
  const [, agentsName, agentsProject] = ACCOUNT.exec(agents) ?? ["", "yaaf-agents", project];
  const detected = credentials.trim() ? keyAccount(credentials) : setup.data?.serviceAccount;
  const controlPlane = detected ?? "CONTROL_PLANE_SERVICE_ACCOUNT";

  return (
    <details open className="rounded-sm border border-line bg-subtle px-3 py-2.5 text-[13px]" data-testid="vertex-setup">
      <summary className="cursor-pointer font-medium text-fg">Set up Google Cloud first</summary>
      <p className="mt-1.5 text-xs text-fg-secondary">
        Run these once, with rights to manage IAM in the project. The commands follow what you type in this form.{" "}
        <a className="text-accent underline" href={DOCS.vertex} target="_blank" rel="noreferrer">
          Full guide
        </a>
      </p>
      <ol className="mt-3 list-decimal space-y-4 pl-5 text-xs text-fg-secondary marker:text-fg-muted">
        <Step title="Turn on the Vertex AI API">
          <Command>{`gcloud services enable aiplatform.googleapis.com --project ${project}`}</Command>
        </Step>
        <Step title="Let the control plane use Vertex AI">
          <span data-testid="vertex-control-plane-account">
            {detected ? (
              <>
                It signs in as <code className="break-all font-mono text-fg">{detected}</code>.
              </>
            ) : setup.isPending && !credentials.trim() ? (
              "Looking up its service account…"
            ) : (
              "yaaf couldn't detect its service account. Put in the one the control plane runs as, or paste a service account key below."
            )}
          </span>
          <Command testId="vertex-grant-command">
            {`gcloud projects add-iam-policy-binding ${project} \\\n  --member serviceAccount:${controlPlane} \\\n  --role roles/aiplatform.user --condition None`}
          </Command>
        </Step>
        <Step title="Create a service account for the agents">
          <span>Agents can use everything this account can, so keep it separate from the control plane's. It needs no role to run agents.</span>
          <Command>{`gcloud iam service-accounts create ${agentsName} --project ${agentsProject}`}</Command>
          {creates && (
            <>
              <span>Let the control plane start engines that run as it:</span>
              <Command>
                {`gcloud iam service-accounts add-iam-policy-binding \\\n  ${agents} \\\n  --project ${agentsProject} \\\n  --member serviceAccount:${controlPlane} \\\n  --role roles/iam.serviceAccountUser`}
              </Command>
            </>
          )}
          <span>Only if agents call Gemini through Vertex AI instead of a Gemini API key:</span>
          <Command>
            {`gcloud projects add-iam-policy-binding ${project} \\\n  --member serviceAccount:${agents} \\\n  --role roles/aiplatform.user --condition None`}
          </Command>
        </Step>
        <Step title={creates ? "Build the workers image" : "Deploy the engine"}>
          <span>
            {creates
              ? "From a checkout of the yaaf repository. It prints the image to paste below. Use the same version as this control plane."
              : "From a checkout of the yaaf repository. It prints the engine to paste below. Use the same version as this control plane."}
          </span>
          <Command>
            {`deploy/vertex-agent-engine/deploy.sh \\\n  --project ${project} --region ${place} \\\n  ${creates ? "--build-only" : `--service-account ${agents}`}`}
          </Command>
        </Step>
        <Step title="Make the control plane reachable">
          {setup.data && (
            <span className="flex items-start gap-1.5" data-testid="vertex-callback-url">
              {setup.data.callbackUrlReachable ? (
                <>
                  <CheckCircle2 className="mt-0.5 size-3.5 shrink-0 text-success" />
                  <span>
                    Agents call back to <code className="break-all font-mono text-fg">{setup.data.callbackUrl}</code>. Google Cloud must be able to
                    open it.
                  </span>
                </>
              ) : (
                <>
                  <TriangleAlert className="mt-0.5 size-3.5 shrink-0 text-warning" />
                  <span>
                    Agents call back to the control plane, and Google Cloud can't open its current address. Restart it with{" "}
                    <code className="font-mono text-fg">YAAF_PUBLIC_URL</code> set to its public https address.
                  </span>
                </>
              )}
            </span>
          )}
          <span>
            Run one control plane instance. Agents call back with a token that only the instance that started their run knows. On Cloud Run, set the
            maximum number of instances to 1.
          </span>
        </Step>
      </ol>
      <p className="mt-4 text-xs text-fg-secondary" data-testid="vertex-cost">
        <span className="font-medium text-fg">Cost:</span> Google bills the CPU and memory agents use while they run.{" "}
        {creates ? "yaaf creates the engine" : "The script deploys the engine"} with no minimum instances, so it scales to zero when idle. If you raise the
        minimum, check whether Google bills idle instances.
      </p>
    </details>
  );
};
