import React, { createContext, useContext, useId, useState } from "react";
import { cx } from "./cx.js";

interface RadioGroupContextValue {
  name: string;
  value: string | undefined;
  disabled: boolean;
  onSelect: (value: string) => void;
}

const RadioGroupContext = createContext<RadioGroupContextValue | null>(null);

export interface RadioGroupProps
  extends Omit<React.HTMLAttributes<HTMLDivElement>, "onChange" | "defaultValue" | "role"> {
  /** Controlled value. */
  value?: string;
  /** Initial value when uncontrolled. */
  defaultValue?: string;
  onValueChange?: (value: string) => void;
  /** Form field name. Generated when omitted. */
  name?: string;
  disabled?: boolean;
  orientation?: "vertical" | "horizontal";
  /** Visible group label. Without it, pass aria-label or aria-labelledby. */
  label?: React.ReactNode;
  children: React.ReactNode;
}

/**
 * A group of native radio inputs. Native inputs give arrow-key navigation,
 * form submission and screen-reader semantics for free.
 */
export const RadioGroup: React.FC<RadioGroupProps> = ({
  value,
  defaultValue,
  onValueChange,
  name,
  disabled = false,
  orientation = "vertical",
  label,
  className,
  children,
  ...rest
}) => {
  const autoName = useId();
  const labelId = useId();
  const [inner, setInner] = useState<string | undefined>(defaultValue);
  const controlled = value !== undefined;
  const current = controlled ? value : inner;

  const onSelect = (next: string) => {
    if (!controlled) setInner(next);
    onValueChange?.(next);
  };

  return (
    <div
      {...rest}
      role="radiogroup"
      aria-labelledby={label ? labelId : rest["aria-labelledby"]}
      aria-disabled={disabled || undefined}
      data-orientation={orientation}
      className={cx("yaaf-radio-group", className)}
    >
      {label ? (
        <div id={labelId} className="yaaf-radio-group-label">
          {label}
        </div>
      ) : null}
      <div className="yaaf-radio-items">
        <RadioGroupContext.Provider value={{ name: name ?? autoName, value: current, disabled, onSelect }}>
          {children}
        </RadioGroupContext.Provider>
      </div>
    </div>
  );
};

export interface RadioProps
  extends Omit<
    React.InputHTMLAttributes<HTMLInputElement>,
    "type" | "name" | "value" | "checked" | "defaultChecked" | "onChange"
  > {
  value: string;
  label?: React.ReactNode;
  /** Secondary text under the label, linked with aria-describedby. */
  description?: React.ReactNode;
}

export const Radio = React.forwardRef<HTMLInputElement, RadioProps>(
  ({ value, label, description, disabled, id, className, ...rest }, ref) => {
    const ctx = useContext(RadioGroupContext);
    const autoId = useId();
    if (!ctx) throw new Error("<Radio> must be rendered inside <RadioGroup>.");
    const inputId = id ?? autoId;
    const descId = description ? `${inputId}-description` : undefined;
    const isDisabled = ctx.disabled || Boolean(disabled);

    return (
      <div className={cx("yaaf-radio", className)} data-disabled={isDisabled || undefined}>
        <input
          {...rest}
          ref={ref}
          id={inputId}
          type="radio"
          className="yaaf-radio-input"
          name={ctx.name}
          value={value}
          checked={ctx.value === value}
          disabled={isDisabled}
          aria-describedby={descId}
          onChange={() => ctx.onSelect(value)}
        />
        {label || description ? (
          <span className="yaaf-radio-text">
            {label ? (
              <label htmlFor={inputId} className="yaaf-radio-label">
                {label}
              </label>
            ) : null}
            {description ? (
              <span id={descId} className="yaaf-radio-description">
                {description}
              </span>
            ) : null}
          </span>
        ) : null}
      </div>
    );
  },
);
Radio.displayName = "Radio";
