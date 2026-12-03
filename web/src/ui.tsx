import { useState, type ReactNode } from "react";
import type { Load } from "./api";
import type { Binding } from "./types";

export const CATALOG_URL = "https://paws.getunbound.ai/catalog";

// Cmd is a shell command with a copy button.
export function Cmd({ text }: { text: string }) {
  const [copied, setCopied] = useState(false);
  const copy = () =>
    navigator.clipboard.writeText(text).then(() => {
      setCopied(true);
      setTimeout(() => setCopied(false), 1200);
    });
  return (
    <span className="cmd">
      <code>{text}</code>
      <button type="button" aria-label={`Copy ${text}`} onClick={copy}>
        {copied ? "Copied" : "Copy"}
      </button>
      <span className="sr-only" role="status">
        {copied ? "Copied" : ""}
      </span>
    </span>
  );
}

export function Empty({ children, role }: { children: ReactNode; role?: "status" | "alert" }) {
  return (
    <div className="empty" role={role}>
      {children}
    </div>
  );
}

// Loaded renders a fetch's loading and error states, and its data through children.
export function Loaded<T>({ load, children }: { load: Load<T>; children: (data: T) => ReactNode }) {
  if (load.state === "loading") return <Empty role="status">Loading…</Empty>;
  if (load.state === "error") return <Empty role="alert">{load.error}</Empty>;
  return <>{children(load.data)}</>;
}

// totalFires adds up the fires of every binding.
export function totalFires(bindings: Binding[]): number {
  return bindings.reduce((n, b) => n + b.fires, 0);
}

// FiresTable lists rows with their fire counts, each with a bar scaled to max.
export function FiresTable({ label, rows, max }: { label: string; rows: { key: string; name: string; fires: number }[]; max: number }) {
  return (
    <table>
      <thead>
        <tr>
          <th>{label}</th>
          <th className="num">Fires</th>
          <th>
            <span className="sr-only">Compared with the busiest</span>
          </th>
        </tr>
      </thead>
      <tbody>
        {rows.map((r) => (
          <tr key={r.key}>
            <td>
              <code>{r.name}</code>
            </td>
            <td className="num">{r.fires}</td>
            <td className="bar-cell">
              <Bar value={r.fires} max={max} />
            </td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

function Bar({ value, max }: { value: number; max: number }) {
  return (
    <div className="bar" aria-hidden="true">
      <span style={{ width: `${(100 * value) / Math.max(1, max)}%` }} />
    </div>
  );
}
