import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { useJSON } from "./api";
import type { InstalledPack, Portal, StatsResponse } from "./types";
import { CATALOG_URL } from "./ui";
import { Activity } from "./views/Activity";
import { Installed } from "./views/Installed";

const tabs = [
  { id: "installed", label: "Installed" },
  { id: "activity", label: "Activity" },
] as const;
type Tab = (typeof tabs)[number]["id"];

const isTab = (s: string | null): s is Tab => tabs.some((t) => t.id === s);

// startTab honours an #activity deep link, else reopens the last tab.
function startTab(): Tab {
  const hash = location.hash.slice(1);
  if (isTab(hash)) return hash;
  try {
    const saved = localStorage.getItem("paws-tab");
    if (isTab(saved)) return saved;
  } catch {
    // Storage can be unavailable (private window); the default tab is fine.
  }
  return "installed";
}

export function App() {
  const [tab, setTab] = useState<Tab>(startTab);
  const tabRefs = useRef(new Map<Tab, HTMLButtonElement>());
  const installed = useJSON<InstalledPack[]>("/api/installed");
  const stats = useJSON<StatsResponse>("/api/stats");
  const portal = useJSON<Portal>("/api/portal");

  useEffect(() => {
    const onHash = () => {
      const hash = location.hash.slice(1);
      if (isTab(hash)) setTab(hash);
    };
    window.addEventListener("hashchange", onHash);
    return () => window.removeEventListener("hashchange", onHash);
  }, []);

  useEffect(() => {
    history.replaceState(null, "", `#${tab}`);
    try {
      localStorage.setItem("paws-tab", tab);
    } catch {
      // Not remembering the tab is harmless.
    }
  }, [tab]);

  // The arrow keys, Home and End move between tabs, as in any tab list.
  const onTabKey = (e: KeyboardEvent) => {
    const i = tabs.findIndex((t) => t.id === tab);
    const next = { ArrowRight: i + 1, ArrowLeft: i - 1, Home: 0, End: tabs.length - 1 }[e.key];
    if (next === undefined) return;
    e.preventDefault();
    const id = tabs[(next + tabs.length) % tabs.length].id;
    setTab(id);
    tabRefs.current.get(id)?.focus();
  };

  return (
    <>
      <header className="page">
        <h1>paws</h1>
        <p>
          Skills that actually fire. Everything here is read from this machine.{" "}
          <a href={CATALOG_URL} target="_blank" rel="noreferrer">
            Browse the catalog
          </a>
        </p>
      </header>
      <nav className="page" role="tablist" aria-label="Views" onKeyDown={onTabKey}>
        {tabs.map((t) => (
          <button
            key={t.id}
            ref={(el) => {
              if (el) tabRefs.current.set(t.id, el);
            }}
            type="button"
            role="tab"
            id={`tab-${t.id}`}
            aria-controls="panel"
            aria-selected={tab === t.id}
            tabIndex={tab === t.id ? 0 : -1}
            data-label={t.label}
            onClick={() => setTab(t.id)}
          >
            {t.label}
          </button>
        ))}
      </nav>
      <main className="page">
        <div id="panel" role="tabpanel" aria-labelledby={`tab-${tab}`} tabIndex={0}>
          {tab === "installed" && <Installed packs={installed} portal={portal} />}
          {tab === "activity" && <Activity stats={stats} />}
        </div>
      </main>
      <footer className="page">
        {stats.state === "ok" && <>Audit log: {stats.data.log}. </>}
        {portal.state === "ok" && portal.data.logged_in ? (
          <>
            Linked to the paws portal{portal.data.account ? ` as ${portal.data.account}` : ""} ({portal.data.api}). Records
            upload at most every {portal.data.sync_minutes} minutes while you use your agent. Run <code>{portal.data.run} logout</code>{" "}
            to stop.
          </>
        ) : (
          "Nothing leaves this machine."
        )}
      </footer>
    </>
  );
}
