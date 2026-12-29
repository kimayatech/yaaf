import React, { createContext, useContext, useState } from "react";
import { DropdownMenu as M } from "radix-ui";
import { Check } from "lucide-react";
import { cn } from "./cn";
import { useOpening } from "./motion";

const OpeningContext = createContext(0);

export const DropdownMenu: React.FC<React.ComponentPropsWithoutRef<typeof M.Root>> = ({ open, defaultOpen, onOpenChange, children, ...props }) => {
  const [inner, setInner] = useState(defaultOpen ?? false);
  const isOpen = open ?? inner;
  const opening = useOpening(isOpen);
  return (
    <M.Root
      open={isOpen}
      onOpenChange={(o) => {
        if (o === isOpen) return;
        setInner(o);
        onOpenChange?.(o);
      }}
      {...props}
    >
      <OpeningContext.Provider value={opening}>{children}</OpeningContext.Provider>
    </M.Root>
  );
};
export const DropdownMenuTrigger = M.Trigger;
export const DropdownMenuGroup = M.Group;
export const DropdownMenuRadioGroup = M.RadioGroup;

export const DropdownMenuContent = React.forwardRef<
  React.ComponentRef<typeof M.Content>,
  React.ComponentPropsWithoutRef<typeof M.Content>
>(({ className, sideOffset = 6, align = "start", ...props }, ref) => {
  const opening = useContext(OpeningContext);
  return (
    <M.Portal key={opening}>
      <M.Content
        ref={ref}
        sideOffset={sideOffset}
        align={align}
        className={cn(
          "z-[var(--yaaf-z-dropdown)] min-w-48 rounded-md border border-line bg-surface p-1 shadow-popover",
          "origin-(--radix-dropdown-menu-content-transform-origin) data-[state=open]:animate-pop-in data-[state=closed]:animate-pop-out data-[state=closed]:pointer-events-none!",
          className,
        )}
        {...props}
      />
    </M.Portal>
  );
});
DropdownMenuContent.displayName = "DropdownMenuContent";

const itemBase =
  "relative flex h-8 cursor-pointer select-none items-center gap-2 rounded-sm px-2 text-[13px] text-fg outline-none " +
  "data-[highlighted]:bg-subtle data-[disabled]:pointer-events-none data-[disabled]:opacity-50 [&_svg]:size-4 [&_svg]:text-fg-muted";

export interface DropdownMenuItemProps extends React.ComponentPropsWithoutRef<typeof M.Item> {
  icon?: React.ReactNode;
  shortcut?: string;
  destructive?: boolean;
}

export const DropdownMenuItem = React.forwardRef<React.ComponentRef<typeof M.Item>, DropdownMenuItemProps>(
  ({ className, icon, shortcut, destructive, children, asChild, ...props }, ref) => {
    const cls = cn(itemBase, destructive && "text-danger [&_svg]:text-danger data-[highlighted]:bg-danger-subtle", className);
    const inner = (content: React.ReactNode) => (
      <>
        {icon}
        <span className="flex-1">{content}</span>
        {shortcut ? <span className="font-mono text-[11px] text-fg-muted">{shortcut}</span> : null}
      </>
    );
    // asChild (e.g. a link): keep a single child element and render the icon/label layout inside it.
    if (asChild && React.isValidElement<{ children?: React.ReactNode }>(children)) {
      return (
        <M.Item ref={ref} asChild className={cls} {...props}>
          {React.cloneElement(children, undefined, inner(children.props.children))}
        </M.Item>
      );
    }
    return (
      <M.Item ref={ref} className={cls} {...props}>
        {inner(children)}
      </M.Item>
    );
  },
);
DropdownMenuItem.displayName = "DropdownMenuItem";

export const DropdownMenuRadioItem = React.forwardRef<
  React.ComponentRef<typeof M.RadioItem>,
  React.ComponentPropsWithoutRef<typeof M.RadioItem>
>(({ className, children, ...props }, ref) => (
  <M.RadioItem ref={ref} className={cn(itemBase, "pr-8", className)} {...props}>
    <span className="flex-1">{children}</span>
    <M.ItemIndicator className="absolute right-2">
      <Check />
    </M.ItemIndicator>
  </M.RadioItem>
));
DropdownMenuRadioItem.displayName = "DropdownMenuRadioItem";

export const DropdownMenuLabel: React.FC<{ children: React.ReactNode; className?: string }> = ({ children, className }) => (
  <M.Label className={cn("px-2 pb-1 pt-1.5 text-xs font-medium text-fg-muted", className)}>{children}</M.Label>
);

export const DropdownMenuSeparator: React.FC = () => <M.Separator className="-mx-1 my-1 h-px bg-line-subtle" />;

export const DropdownMenuCheckboxItem = React.forwardRef<
  React.ComponentRef<typeof M.CheckboxItem>,
  React.ComponentPropsWithoutRef<typeof M.CheckboxItem>
>(({ className, children, ...props }, ref) => (
  <M.CheckboxItem ref={ref} className={cn(itemBase, "pr-8", className)} {...props}>
    <span className="flex-1">{children}</span>
    <M.ItemIndicator className="absolute right-2">
      <Check />
    </M.ItemIndicator>
  </M.CheckboxItem>
));
DropdownMenuCheckboxItem.displayName = "DropdownMenuCheckboxItem";
