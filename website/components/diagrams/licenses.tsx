import fs from 'node:fs';
import path from 'node:path';

// The Go modules in what bacon ships and their licenses, from
// content/licenses.json, which tools/licenses.py writes. Read at build time.

interface Module {
  path: string;
  version?: string;
  license: string;
  direct?: boolean;
}

interface Data {
  date: string;
  bacon: Module[];
  gui: Module[];
  contrib: Record<'cli' | 'compose' | 'buildx', Module[]>;
}

type Lang = 'en' | 'ja';

const words = {
  en: {
    module: 'Module',
    version: 'Version',
    license: 'License',
    program: 'Program',
    modules: 'Modules',
    licenses: 'Licenses',
    all: (n: number) => `All ${n} modules`,
    asOf: (d: string) => `As of ${d}.`,
    names: { cli: 'docker (Docker CLI)', compose: 'docker compose', buildx: 'docker buildx' },
  },
  ja: {
    module: 'モジュール',
    version: '版',
    license: 'ライセンス',
    program: 'プログラム',
    modules: 'モジュール数',
    licenses: 'ライセンスの内訳',
    all: (n: number) => `${n} 個のモジュールすべて`,
    asOf: (d: string) => `${d} 時点。`,
    names: { cli: 'docker (Docker CLI)', compose: 'docker compose', buildx: 'docker buildx' },
  },
};

const load = (): Data => JSON.parse(fs.readFileSync(path.join(process.cwd(), 'content/licenses.json'), 'utf8'));

function Table({ mods, lang, version = true }: { mods: Module[]; lang: Lang; version?: boolean }) {
  const w = words[lang];
  return (
    <div className="not-prose my-4 overflow-x-auto rounded-xl border">
      <table className="w-full text-sm">
        <thead className="bg-fd-muted/50">
          <tr>
            <th className="p-2 pl-3 text-left font-medium">{w.module}</th>
            {version && <th className="p-2 text-left font-medium">{w.version}</th>}
            <th className="p-2 pr-3 text-left font-medium">{w.license}</th>
          </tr>
        </thead>
        <tbody>
          {mods.map((m) => (
            <tr key={m.path} className="border-t">
              <td className="p-2 pl-3 font-mono text-xs">
                <a href={`https://pkg.go.dev/${m.path}`} className="hover:underline">
                  {m.path}
                </a>
              </td>
              {version && <td className="p-2 font-mono text-xs text-fd-muted-foreground">{m.version}</td>}
              <td className="p-2 pr-3">{m.license}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function count(mods: Module[]) {
  const c = new Map<string, number>();
  for (const m of mods) for (const l of m.license.split(' / ')) c.set(l, (c.get(l) ?? 0) + 1);
  return [...c].sort((a, b) => b[1] - a[1]).map(([l, n]) => `${l} ${n}`).join(', ');
}

/** The modules of bacon: which = direct (required by go.mod) or indirect; gui = what the tray app adds. */
export function GoModules({ which, lang = 'en' }: { which: 'direct' | 'indirect' | 'gui'; lang?: Lang }) {
  const d = load();
  const mods = which === 'gui' ? d.gui : d.bacon.filter((m) => (which === 'direct') === !!m.direct);
  return (
    <>
      <Table mods={mods} lang={lang} />
      <p className="text-xs text-fd-muted-foreground">
        {count(mods)}. {words[lang].asOf(d.date)}
      </p>
    </>
  );
}

/** The number of modules of the bacon modules, for the text. */
export function ModuleCount({ which }: { which: 'direct' | 'indirect' | 'gui' | 'contrib' }) {
  const d = load();
  if (which === 'gui') return <>{d.gui.length}</>;
  if (which === 'contrib') return <>{new Set(Object.values(d.contrib).flat().map((m) => m.path)).size}</>;
  return <>{d.bacon.filter((m) => (which === 'direct') === !!m.direct).length}</>;
}

/** The programs of bacon-docker, with the number of their modules and licenses; then all of them. */
export function ContribModules({ lang = 'en' }: { lang?: Lang }) {
  const d = load();
  const w = words[lang];
  const all = new Map<string, Module>();
  for (const mods of Object.values(d.contrib)) for (const m of mods) all.set(m.path, m);
  const sorted = [...all.values()].sort((a, b) => a.path.toLowerCase().localeCompare(b.path.toLowerCase()));
  return (
    <>
      <div className="not-prose my-4 overflow-x-auto rounded-xl border">
        <table className="w-full text-sm">
          <thead className="bg-fd-muted/50">
            <tr>
              <th className="p-2 pl-3 text-left font-medium">{w.program}</th>
              <th className="p-2 text-right font-medium">{w.modules}</th>
              <th className="p-2 pr-3 text-left font-medium">{w.licenses}</th>
            </tr>
          </thead>
          <tbody>
            {(['cli', 'compose', 'buildx'] as const).map((p) => (
              <tr key={p} className="border-t">
                <td className="p-2 pl-3">{w.names[p]}</td>
                <td className="p-2 text-right tabular-nums">{d.contrib[p].length}</td>
                <td className="p-2 pr-3 text-xs">{count(d.contrib[p])}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <details className="my-4">
        <summary className="cursor-pointer text-sm font-medium">{w.all(sorted.length)}</summary>
        <Table mods={sorted} lang={lang} version={false} />
      </details>
    </>
  );
}
