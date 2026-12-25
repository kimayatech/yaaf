import React, { useMemo, useState } from "react";
import {
  flexRender,
  getCoreRowModel,
  getFilteredRowModel,
  getPaginationRowModel,
  getSortedRowModel,
  useReactTable,
  type CellContext,
  type ColumnDef,
  type HeaderContext,
  type Row,
  type RowSelectionState,
  type SortingState,
  type Updater,
  type VisibilityState,
} from "@tanstack/react-table";
import { ArrowDown, ArrowUp, ChevronLeft, ChevronRight, Columns3 } from "lucide-react";
import { cn } from "./cn";
import { Button } from "./Button";
import { Checkbox } from "./Controls";
import { Skeleton } from "./Feedback";
import { Input } from "./Input";
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuLabel,
  DropdownMenuTrigger,
} from "./DropdownMenu";

export type { ColumnDef, RowSelectionState } from "@tanstack/react-table";

/** Opt-in text filter shown at the start of the toolbar. */
export interface DataTableFilter {
  placeholder?: string;
  /** Accessible name of the search box. Defaults to "Filter rows". */
  label?: string;
}

/** Opt-in row selection with a checkbox column. Keys are row ids, so pass `getRowId`. */
export interface DataTableSelection<T> {
  selected: RowSelectionState;
  onSelectedChange: (selected: RowSelectionState) => void;
  /** Rows for which this returns false get a disabled checkbox. */
  isRowSelectable?: (row: T) => boolean;
}

const SELECT_COLUMN_ID = "__select";

function selectionColumn<T>(): ColumnDef<T, unknown> {
  return {
    id: SELECT_COLUMN_ID,
    size: 40,
    enableSorting: false,
    enableHiding: false,
    enableGlobalFilter: false,
    header: ({ table }: HeaderContext<T, unknown>) => (
      <Checkbox
        aria-label="Select all rows on this page"
        data-testid="table-select-all"
        checked={
          table.getIsAllPageRowsSelected() ? true : table.getIsSomePageRowsSelected() ? "indeterminate" : false
        }
        onCheckedChange={(v) => table.toggleAllPageRowsSelected(v === true)}
      />
    ),
    cell: ({ row }: CellContext<T, unknown>) => (
      <Checkbox
        aria-label="Select row"
        data-testid="table-select-row"
        checked={row.getIsSelected()}
        disabled={!row.getCanSelect()}
        onCheckedChange={(v) => row.toggleSelected(v === true)}
        // Toggling the checkbox must not also open the row.
        onClick={(e) => e.stopPropagation()}
      />
    ),
  };
}

export interface DataTableProps<T> {
  columns: ColumnDef<T, any>[];
  data: T[];
  getRowId?: (row: T) => string;
  onRowClick?: (row: T) => void;
  /** Rendered when there are no rows (after loading). */
  empty?: React.ReactNode;
  loading?: boolean;
  /**
   * Shown instead of the rows when loading failed (e.g. an error state with Retry). A failed
   * load must never look like an empty list.
   */
  error?: React.ReactNode;
  /** Client-side page size. Ignored when `serverPage` is set. */
  pageSize?: number;
  /** Server-side pagination: current offset, page size, total and a setter. */
  serverPage?: { offset: number; limit: number; total: number; onOffsetChange: (o: number) => void };
  initialSorting?: SortingState;
  /** Toolbar content shown left of the column picker (filters, search). */
  toolbar?: React.ReactNode;
  /** Allow hiding columns. */
  columnPicker?: boolean;
  /**
   * Opt-in client-side text filter (a search box in the toolbar) that matches any string or
   * number column, case-insensitively. With `serverPage` it only filters the loaded page.
   */
  filter?: boolean | DataTableFilter;
  /** Opt-in row selection: adds a checkbox column. Controlled; keys are row ids from `getRowId`. */
  selection?: DataTableSelection<T>;
  rowTestId?: string;
  dense?: boolean;
  className?: string;
  "aria-label": string;
}

export function DataTable<T>({
  columns,
  data,
  getRowId,
  onRowClick,
  empty,
  loading,
  error,
  pageSize = 25,
  serverPage,
  initialSorting = [],
  toolbar,
  columnPicker = true,
  filter,
  selection,
  rowTestId,
  dense,
  className,
  ...rest
}: DataTableProps<T>) {
  const [sorting, setSorting] = useState<SortingState>(initialSorting);
  const [visibility, setVisibility] = useState<VisibilityState>({});
  const [globalFilter, setGlobalFilter] = useState("");
  const filterOpts: DataTableFilter | undefined = filter ? (filter === true ? {} : filter) : undefined;
  const selectable = Boolean(selection);
  const allColumns = useMemo<ColumnDef<T, any>[]>(
    () => (selectable ? [selectionColumn<T>(), ...columns] : columns),
    [columns, selectable],
  );
  const isRowSelectable = selection?.isRowSelectable;
  const table = useReactTable({
    data,
    columns: allColumns,
    state: {
      sorting,
      columnVisibility: visibility,
      ...(filterOpts ? { globalFilter } : {}),
      ...(selection ? { rowSelection: selection.selected } : {}),
    },
    onSortingChange: setSorting,
    onColumnVisibilityChange: setVisibility,
    getRowId: getRowId ? (r) => getRowId(r) : undefined,
    getCoreRowModel: getCoreRowModel(),
    getSortedRowModel: getSortedRowModel(),
    ...(filterOpts
      ? {
          getFilteredRowModel: getFilteredRowModel(),
          globalFilterFn: "includesString" as const,
          onGlobalFilterChange: setGlobalFilter,
        }
      : {}),
    ...(selection
      ? {
          enableRowSelection: isRowSelectable ? (row: Row<T>) => isRowSelectable(row.original) : true,
          onRowSelectionChange: (updater: Updater<RowSelectionState>) =>
            selection.onSelectedChange(typeof updater === "function" ? updater(selection.selected) : updater),
        }
      : { enableRowSelection: false }),
    ...(serverPage ? {} : { getPaginationRowModel: getPaginationRowModel() }),
    initialState: { pagination: { pageSize } },
  });

  const rows = table.getRowModel().rows;
  const filtering = Boolean(filterOpts && globalFilter.trim());
  const total = serverPage ? serverPage.total : filterOpts ? table.getFilteredRowModel().rows.length : data.length;
  const from = serverPage ? serverPage.offset + 1 : table.getState().pagination.pageIndex * pageSize + 1;
  const to = serverPage ? Math.min(serverPage.offset + serverPage.limit, total) : Math.min(from + pageSize - 1, total);
  const canPrev = serverPage ? serverPage.offset > 0 : table.getCanPreviousPage();
  const canNext = serverPage ? serverPage.offset + serverPage.limit < total : table.getCanNextPage();
  const showPager = !error && total > (serverPage ? serverPage.limit : pageSize);

  return (
    <div className={cn("flex flex-col gap-3", className)}>
      {(toolbar || columnPicker || filterOpts) && (
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex flex-1 flex-wrap items-center gap-2">
            {filterOpts ? (
              <Input
                type="search"
                value={globalFilter}
                onChange={(e) => setGlobalFilter(e.target.value)}
                placeholder={filterOpts.placeholder ?? "Filter…"}
                aria-label={filterOpts.label ?? "Filter rows"}
                data-testid="table-filter"
                className="w-60 max-w-full"
              />
            ) : null}
            {toolbar}
          </div>
          {columnPicker && (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button variant="secondary" size="sm" aria-label="Choose columns">
                  <Columns3 />
                  Columns
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuLabel>Show columns</DropdownMenuLabel>
                {table
                  .getAllLeafColumns()
                  .filter((c) => c.getCanHide())
                  .map((c) => (
                    <DropdownMenuCheckboxItem
                      key={c.id}
                      checked={c.getIsVisible()}
                      onCheckedChange={(v) => c.toggleVisibility(Boolean(v))}
                      onSelect={(e) => e.preventDefault()}
                    >
                      {typeof c.columnDef.header === "string" ? c.columnDef.header : c.id}
                    </DropdownMenuCheckboxItem>
                  ))}
              </DropdownMenuContent>
            </DropdownMenu>
          )}
        </div>
      )}

      <div className="relative overflow-x-auto rounded-md border border-line bg-surface shadow-sm">
        <table className="w-full border-collapse text-left text-[13px]" aria-label={rest["aria-label"]}>
          <thead className="bg-canvas">
            {table.getHeaderGroups().map((hg) => (
              <tr key={hg.id} className="border-b border-line">
                {hg.headers.map((h) => {
                  const sortable = h.column.getCanSort();
                  const dir = h.column.getIsSorted();
                  const meta = h.column.columnDef.meta as { align?: "right" } | undefined;
                  return (
                    <th
                      key={h.id}
                      scope="col"
                      aria-sort={dir === "asc" ? "ascending" : dir === "desc" ? "descending" : undefined}
                      className={cn(
                        "h-9 whitespace-nowrap px-3 text-xs font-medium text-fg-muted",
                        meta?.align === "right" && "text-right",
                      )}
                      style={{ width: h.getSize() !== 150 ? h.getSize() : undefined }}
                    >
                      {h.isPlaceholder ? null : sortable ? (
                        <button
                          type="button"
                          onClick={h.column.getToggleSortingHandler()}
                          className={cn(
                            "inline-flex cursor-pointer items-center gap-1 hover:text-fg",
                            meta?.align === "right" && "flex-row-reverse",
                          )}
                        >
                          {flexRender(h.column.columnDef.header, h.getContext())}
                          {dir === "asc" ? <ArrowUp className="size-3" /> : dir === "desc" ? <ArrowDown className="size-3" /> : null}
                        </button>
                      ) : (
                        flexRender(h.column.columnDef.header, h.getContext())
                      )}
                    </th>
                  );
                })}
              </tr>
            ))}
          </thead>
          <tbody>
            {error
              ? null
              : loading
              ? Array.from({ length: 5 }).map((_, i) => (
                  <tr key={i} className="border-b border-line-subtle last:border-0">
                    {table.getVisibleLeafColumns().map((c) => (
                      <td key={c.id} className="px-3 py-3">
                        <Skeleton className="h-3.5 w-3/4" />
                      </td>
                    ))}
                  </tr>
                ))
              : rows.map((row) => {
                  const selected = selectable && row.getIsSelected();
                  return (
                    <tr
                      key={row.id}
                      data-testid={rowTestId}
                      data-state={selected ? "selected" : undefined}
                      onClick={onRowClick ? () => onRowClick(row.original) : undefined}
                      onKeyDown={
                        onRowClick
                          ? (e) => {
                              // Only when the row itself has focus, not a control inside it.
                              if (e.key === "Enter" && e.target === e.currentTarget) onRowClick(row.original);
                            }
                          : undefined
                      }
                      tabIndex={onRowClick ? 0 : undefined}
                      className={cn(
                        "border-b border-line-subtle last:border-0",
                        selected && "bg-accent-subtle",
                        // Keyboard focus must be visible. Outlines on <tr> are not painted reliably and an
                        // outward offset is clipped by the scrolling wrapper, so the kit's yaaf-focus-row
                        // draws an inset ring on the cells instead.
                        onRowClick && "yaaf-focus-row cursor-pointer",
                        onRowClick && !selected && "hover:bg-canvas",
                      )}
                    >
                      {row.getVisibleCells().map((cell) => {
                        const meta = cell.column.columnDef.meta as { align?: "right" } | undefined;
                        return (
                          <td
                            key={cell.id}
                            className={cn(
                              "px-3 align-middle text-fg-secondary",
                              dense ? "py-1.5" : "py-2.5",
                              meta?.align === "right" && "text-right tabular-nums",
                            )}
                          >
                            {flexRender(cell.column.columnDef.cell, cell.getContext())}
                          </td>
                        );
                      })}
                    </tr>
                  );
                })}
          </tbody>
        </table>
        {error ? (
          <div className="border-t border-line-subtle" data-testid="table-error">
            {error}
          </div>
        ) : !loading && rows.length === 0 ? (
          filtering && data.length > 0 ? (
            <div className="border-t border-line-subtle px-3 py-6 text-center text-xs text-fg-muted" data-testid="table-no-matches">
              No rows match “{globalFilter.trim()}”.
            </div>
          ) : (
            <div className="border-t border-line-subtle">{empty}</div>
          )
        ) : null}
      </div>

      {showPager && (
        <div className="flex items-center justify-between text-xs text-fg-muted">
          <span className="tabular-nums">
            {from}–{to} of {total}
          </span>
          <div className="flex items-center gap-1">
            <Button
              variant="secondary"
              size="icon-sm"
              aria-label="Previous page"
              disabled={!canPrev}
              onClick={() =>
                serverPage
                  ? serverPage.onOffsetChange(Math.max(0, serverPage.offset - serverPage.limit))
                  : table.previousPage()
              }
            >
              <ChevronLeft />
            </Button>
            <Button
              variant="secondary"
              size="icon-sm"
              aria-label="Next page"
              disabled={!canNext}
              onClick={() =>
                serverPage ? serverPage.onOffsetChange(serverPage.offset + serverPage.limit) : table.nextPage()
              }
            >
              <ChevronRight />
            </Button>
          </div>
        </div>
      )}
    </div>
  );
}
