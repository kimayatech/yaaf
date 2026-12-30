import React, { useEffect, useRef, useState } from "react";
import { Dialog as D } from "radix-ui";
import { ArrowLeft, Check, Lock, X } from "lucide-react";
import { Button } from "./Button";
import { cn } from "./cn";
import { Collapse } from "./motion";

export interface WizardStep {
  id: string;
  title: string;
  /** One line under the title in the step rail. */
  hint?: string;
}

export interface WizardProps {
  /** What is being made, e.g. "New agent". Shown in the top bar. */
  title: string;
  steps: WizardStep[];
  /** Index of the step on screen. */
  step: number;
  onStepChange: (step: number) => void;
  /** Steps up to this index can be opened from the rail (visited or valid). */
  reachable?: number;
  /** Steps to mark done in the rail; defaults to every step before the current one. */
  completed?: number[];
  /** Whether the step on screen is complete enough to go on. */
  canContinue?: boolean;
  onClose: () => void;
  /** When true, closing asks before throwing the entered values away. */
  dirty?: boolean;
  /** Label and action of the last step's primary button. */
  finishLabel: string;
  onFinish: () => void;
  finishing?: boolean;
  finishTestId?: string;
  /** Extra buttons to the left of the primary one (e.g. "Test connection"). */
  actions?: React.ReactNode;
  /** Optional panel to the right of the step (summary, help, docs). */
  aside?: React.ReactNode;
  /** Heading and description of the step on screen; defaults to the step title. */
  heading?: React.ReactNode;
  description?: React.ReactNode;
  /** When set and false, the person lacks the role for this flow: show why instead of the steps. */
  allowed?: boolean;
  /** Shown when allowed is false, e.g. "Connecting MCP servers needs the Admin role." */
  deniedMessage?: React.ReactNode;
  "data-testid"?: string;
  children: React.ReactNode;
}

/**
 * Full-page, step-by-step flow for setups that need room: several steps,
 * outside setup, or a test before saving. Quick edits stay in dialogs.
 */
export const Wizard: React.FC<WizardProps> = ({
  title,
  steps,
  step,
  onStepChange,
  reachable = step,
  completed,
  canContinue = true,
  onClose,
  dirty,
  finishLabel,
  onFinish,
  finishing,
  finishTestId,
  actions,
  aside,
  heading,
  description,
  allowed = true,
  deniedMessage,
  children,
  ...props
}) => {
  const [confirmClose, setConfirmClose] = useState(false);
  const mainRef = useRef<HTMLDivElement>(null);
  const last = step === steps.length - 1;
  const current = steps[step];

  const requestClose = () => {
    // Leaving mid-save would let the save finish somewhere unexpected.
    if (finishing) return;
    if (dirty) setConfirmClose(true);
    else onClose();
  };
  // Which way the step on screen slides in; none for the step the wizard opens on.
  const [slide, setSlide] = useState<{ step: number; className?: string }>({ step });
  if (slide.step !== step) setSlide({ step, className: step > slide.step ? "animate-step-next" : "animate-step-back" });
  const headingRef = useRef<HTMLHeadingElement>(null);

  // Each step starts at the top, with focus on its first field.
  useEffect(() => {
    mainRef.current?.scrollTo({ top: 0 });
    const first = mainRef.current?.querySelector<HTMLElement>(
      "[data-wizard-body] input:not([type=hidden]):not([disabled]):not(.sr-only), [data-wizard-body] textarea, [data-wizard-body] select",
    );
    // Steps with no field (instructions, results, review) focus their heading.
    (first ?? headingRef.current)?.focus({ preventScroll: true });
  }, [step]);

  // While saving, nothing may leave the wizard or change step: the save would
  // finish somewhere unexpected, or the step it reports on would be gone.
  const goToStep = (i: number) => {
    if (finishing) return;
    onStepChange(i);
  };
  const discard = () => {
    if (finishing) return;
    onClose();
  };

  const next = () => {
    if (!canContinue || finishing) return;
    if (last) onFinish();
    else goToStep(step + 1);
  };

  return (
    <D.Root open onOpenChange={(open) => !open && requestClose()}>
    <D.Portal>
    <D.Content
      aria-describedby={undefined}
      onOpenAutoFocus={(e) => e.preventDefault()}
      onEscapeKeyDown={(e) => {
        e.preventDefault();
        requestClose();
      }}
      onPointerDownOutside={(e) => e.preventDefault()}
      className="fixed inset-0 z-[var(--yaaf-z-modal)] flex flex-col bg-canvas focus:outline-none"
      data-wizard
      data-testid={props["data-testid"]}
    >
      <header className="flex h-14 shrink-0 items-center gap-3 border-b border-line bg-surface px-4">
        <button
          type="button"
          onClick={requestClose}
          disabled={finishing}
          aria-label="Close"
          data-testid="wizard-close"
          className="rounded-sm p-1.5 text-fg-muted transition-colors hover:bg-subtle hover:text-fg cursor-pointer"
        >
          <X className="size-4" />
        </button>
        <div className="h-5 w-px bg-line" aria-hidden />
        <D.Title className="text-sm font-semibold text-fg">{title}</D.Title>
        <span className="ml-auto text-xs text-fg-muted" data-testid="wizard-progress">
          Step {step + 1} of {steps.length}
        </span>
      </header>

      <Collapse open={confirmClose}>
        <div className="flex items-center gap-3 border-b border-warning/40 bg-warning-subtle px-4 py-2 text-[13px] text-fg" role="alert">
          <span>Discard this setup? What you entered will be lost.</span>
          <div className="ml-auto flex gap-2">
            <Button size="sm" variant="ghost" onClick={() => setConfirmClose(false)}>
              Keep editing
            </Button>
            <Button size="sm" variant="danger" onClick={discard} disabled={finishing} data-testid="wizard-discard">
              Discard
            </Button>
          </div>
        </div>
      </Collapse>

      <div className="flex min-h-0 flex-1">
        <nav aria-label="Steps" className="hidden w-64 shrink-0 border-r border-line bg-surface px-3 py-6 md:block">
          <ol className="flex flex-col gap-1">
            {steps.map((s, i) => {
              const done = i !== step && (completed ? completed.includes(i) : i < step);
              const active = i === step;
              const open = i <= reachable && !active;
              return (
                <li key={s.id}>
                  <button
                    type="button"
                    disabled={!open || !allowed || finishing}
                    onClick={() => goToStep(i)}
                    aria-current={active ? "step" : undefined}
                    data-testid={`wizard-step-${s.id}`}
                    className={cn(
                      "flex w-full items-start gap-3 rounded-md px-2.5 py-2 text-left transition-colors",
                      active && "bg-accent-subtle",
                      open && !finishing && "hover:bg-subtle cursor-pointer",
                      (!open || finishing) && !active && "cursor-default",
                    )}
                  >
                    <span
                      className={cn(
                        "mt-px flex size-5 shrink-0 items-center justify-center rounded-full border text-[11px] font-semibold transition-colors",
                        active && "border-accent bg-accent text-on-accent",
                        done && "border-accent text-accent-text",
                        !active && !done && "border-line text-fg-muted",
                      )}
                    >
                      {done ? <Check className="size-3 animate-pop-in" /> : i + 1}
                    </span>
                    <span className="flex min-w-0 flex-col">
                      <span className={cn("text-[13px] font-medium", active || done ? "text-fg" : "text-fg-secondary")}>{s.title}</span>
                      {s.hint && <span className="text-xs text-fg-muted">{s.hint}</span>}
                    </span>
                  </button>
                </li>
              );
            })}
          </ol>
        </nav>

        <div ref={mainRef} className="min-w-0 flex-1 overflow-y-auto">
          <div className={cn("mx-auto flex gap-8 px-6 py-8", aside ? "max-w-6xl" : "max-w-3xl")}>
            <form
              className="flex min-w-0 flex-1 flex-col gap-6"
              onSubmit={(e) => {
                e.preventDefault();
                next();
              }}
              id="wizard-form"
            >
              <div key={`heading-${step}`} className={cn("flex flex-col gap-1", slide.className)}>
                <h1 ref={headingRef} tabIndex={-1} className="text-xl font-semibold tracking-tight text-fg focus:outline-none">
                  {heading ?? current?.title}
                </h1>
                {description && <p className="text-[13px] text-fg-secondary">{description}</p>}
              </div>
              <div
                key={step}
                data-wizard-body
                className={cn("flex flex-col gap-5 text-[13px] text-fg-secondary", slide.className)}
              >
                {allowed ? (
                  children
                ) : (
                  <div className="flex items-center gap-2 rounded-md border border-line bg-surface p-4 text-fg-secondary" data-testid="wizard-denied">
                    <Lock className="size-4 shrink-0 text-fg-muted" />
                    {deniedMessage ?? "Your role can't make this change. Ask an admin."}
                  </div>
                )}
              </div>
            </form>
            {aside && <aside className="hidden w-80 shrink-0 lg:block">{aside}</aside>}
          </div>
        </div>
      </div>

      <footer className="flex h-16 shrink-0 items-center gap-2 border-t border-line bg-surface px-4">
        <div className="mx-auto flex w-full max-w-6xl items-center gap-2">
          {step > 0 ? (
            <Button variant="ghost" onClick={() => goToStep(step - 1)} disabled={finishing} data-testid="wizard-back">
              <ArrowLeft />
              Back
            </Button>
          ) : (
            <Button variant="ghost" onClick={requestClose} disabled={finishing}>
              Cancel
            </Button>
          )}
          <div className="ml-auto flex items-center gap-2">
            {actions}
            <Button
              variant="primary"
              type="submit"
              form="wizard-form"
              disabled={!canContinue || !allowed}
              loading={last && finishing}
              data-testid={last ? finishTestId : "wizard-next"}
            >
              {last ? finishLabel : "Continue"}
            </Button>
          </div>
        </div>
      </footer>
    </D.Content>
    </D.Portal>
    </D.Root>
  );
};
