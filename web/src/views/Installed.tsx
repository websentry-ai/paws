import type { Load } from "../api";
import type { InstalledPack, Portal } from "../types";
import { CATALOG_URL, Cmd, Empty, FiresTable, Loaded, totalFires } from "../ui";

export function Installed({ packs, portal }: { packs: Load<InstalledPack[]>; portal: Load<Portal> }) {
  const fromPortal = portal.state === "ok" ? portal.data.skills : [];
  const run = portal.state === "ok" ? portal.data.run : "unbound-paws";
  return (
    <Loaded load={packs}>
      {(packs) => {
        if (!packs.length && !fromPortal.length) {
          return (
            <Empty>
              No packs installed yet.{" "}
              <a href={CATALOG_URL} target="_blank" rel="noreferrer">
                Browse the catalog
              </a>
              , or run <Cmd text={`${run} add writing`} />
            </Empty>
          );
        }
        const max = Math.max(
          1,
          ...packs.flatMap((p) => p.bindings.map((b) => b.fires)),
          ...fromPortal.map((s) => totalFires(s.bindings)),
        );
        const portalCard = fromPortal.length > 0 && (
          <section className="card" key="portal" aria-labelledby="portal-title">
            <div className="row">
              <h2 className="grow" id="portal-title">
                From the portal
              </h2>
              <span className="badge">portal</span>
            </div>
            <p className="desc">
              Skills turned on in the paws portal. Change them there. paws checks for changes in the background when you message your agent,
              at most every 30 seconds, so a change can take one more message to arrive. To apply it now, run{" "}
              <code>{run} sync</code>.
            </p>
            <FiresTable
              label="Skill"
              max={max}
              rows={fromPortal.map((s) => ({ key: s.name, name: s.name, fires: totalFires(s.bindings) }))}
            />
          </section>
        );
        const packCards = packs.map((p) => {
          const id = `pack-${p.scope}-${p.name}`;
          return (
            <section className="card" key={id} aria-labelledby={id}>
              <div className="row">
                <h2 className="grow" id={id}>
                  {p.name}
                </h2>
                <span className="badge">{p.scope}</span>
              </div>
              <p className="desc">
                Installed {new Date(p.at).toLocaleString()}
                {p.skills?.length ? ` · skills: ${p.skills.join(", ")}` : ""}
                {p.picks
                  ? ` · ${Object.entries(p.picks)
                      .map(([group, option]) => `${group}: ${option}`)
                      .join(", ")}`
                  : ""}
              </p>
              <FiresTable label="Binding" max={max} rows={p.bindings.map((b) => ({ key: b.path, name: b.name, fires: b.fires }))} />
              <p className="desc after-table">
                <Cmd text={`${run} remove ${p.scope === "project" ? "--project " : ""}${p.name}`} />
              </p>
            </section>
          );
        });
        return [portalCard, ...packCards];
      }}
    </Loaded>
  );
}
