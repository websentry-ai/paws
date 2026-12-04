import { useEffect, useState } from "react";

export type Load<T> = { state: "loading" } | { state: "ok"; data: T } | { state: "error"; error: string };

// `paws ui` opens /#t=<link>. The link works once: the page trades it for this run's session and keeps
// that in sessionStorage, which only pages from this exact origin (port included) can read. The session
// goes in a header, never a cookie, because a browser sends cookies to every port on 127.0.0.1.
const SESSION_KEY = "paws-session";
const link = /^#t=([0-9a-f]+)$/.exec(location.hash)?.[1];
if (link) history.replaceState(null, "", location.pathname + location.search);

let session: Promise<string | null> | undefined;

function getSession(): Promise<string | null> {
  session ??= link
    ? fetch("/api/session", { cache: "no-store", headers: { "X-Paws-Link": link } })
        .then((r) => (r.ok ? (r.json() as Promise<{ session: string }>) : null))
        .then((d) => {
          if (d) store(d.session);
          return d?.session ?? null;
        })
    : Promise.resolve(stored());
  return session;
}

function stored(): string | null {
  try {
    return sessionStorage.getItem(SESSION_KEY);
  } catch {
    return null;
  }
}

function store(s: string) {
  try {
    sessionStorage.setItem(SESSION_KEY, s);
  } catch {
    // Without storage the session lasts until the tab reloads.
  }
}

// useJSON fetches one read-only endpoint of `paws ui` once.
export function useJSON<T>(path: string): Load<T> {
  const [load, setLoad] = useState<Load<T>>({ state: "loading" });
  useEffect(() => {
    let live = true;
    getSession()
      .then((s) => fetch(path, { cache: "no-store", headers: s ? { "X-Paws-Session": s } : {} }))
      .then((r) => {
        if (r.status === 401) throw new Error("This tab has no paws ui session. Open the link that unbound-paws ui printed, or run it again.");
        if (!r.ok) throw new Error(`paws ui answered ${path} with HTTP ${r.status}.`);
        return r.json() as Promise<T>;
      })
      .then((data) => live && setLoad({ state: "ok", data }))
      .catch((e: unknown) => live && setLoad({ state: "error", error: errorText(e) }));
    return () => {
      live = false;
    };
  }, [path]);
  return load;
}

// errorText says why a fetch failed. fetch rejects with a TypeError when the server isn't there at all.
function errorText(e: unknown): string {
  if (e instanceof TypeError) return "Can't reach paws ui. Is it still running?";
  return e instanceof Error ? e.message : String(e);
}
