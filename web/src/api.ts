import { useEffect, useState } from "react";

export type Load<T> = { state: "loading" } | { state: "ok"; data: T } | { state: "error"; error: string };

// useJSON fetches one read-only endpoint of `paws ui` once.
export function useJSON<T>(path: string): Load<T> {
  const [load, setLoad] = useState<Load<T>>({ state: "loading" });
  useEffect(() => {
    let live = true;
    fetch(path, { cache: "no-store" })
      .then((r) => {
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
