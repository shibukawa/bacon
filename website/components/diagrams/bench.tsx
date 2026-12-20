import fs from 'node:fs';
import path from 'node:path';

// Results of tools/bench (go run ./tools/bench -out FILE), one JSON file per
// machine and CLI in content/bench. Read at build time.

interface Test {
  id: string;
  name: string;
  value: number;
  unit: string;
}

interface Result {
  cli: string;
  version: string;
  os: string;
  arch: string;
  cpu: string;
  memoryMB: number;
  date: string;
  runs: number;
  tests: Test[];
}

const osName: Record<string, string> = { windows: 'Windows', darwin: 'macOS', linux: 'Linux' };

function load(): Result[] {
  const dir = path.join(process.cwd(), 'content/bench');
  if (!fs.existsSync(dir)) return [];
  return fs
    .readdirSync(dir)
    .filter((f) => f.endsWith('.json'))
    .sort()
    .map((f) => JSON.parse(fs.readFileSync(path.join(dir, f), 'utf8')) as Result);
}

function format(t: Test | undefined) {
  if (!t) return '—';
  if (t.unit === 'ms' && t.value >= 1000) return `${(t.value / 1000).toFixed(2)} s`;
  return `${Math.round(t.value)} ${t.unit}`;
}

// The names of the tests in Japanese, by their ID; the files have them in English.
const ja: Record<string, string> = {
  start: 'コンテナの起動と削除 (alpine true)',
  postgres: 'PostgreSQL の起動から接続を受け付けるまで',
  syscalls: 'システムコール 100 万回 (dd bs=1)、起動を含む',
  exec: '/bin/true を 200 回 (fork と exec)、起動を含む',
  files: '/usr と /lib を tar で写して消す、起動を含む',
  'pgbench-init': 'pgbench: 100 万行の読み込み (-i -s 10)',
  'pgbench-select': 'pgbench: 読み取りだけのクエリ、4 クライアント (-S)、1 秒あたりのトランザクション',
  'pgbench-tpcb': 'pgbench: TPC-B 風の更新、4 クライアント、1 秒あたりのトランザクション',
  memory: 'アイドルのコンテナ 10 個が使うホストのメモリ',
};

const words = {
  en: { test: 'Test', median: (n: number) => `median of ${n} runs`, container: "Apple's container" },
  ja: { test: 'テスト', median: (n: number) => `${n} 回の中央値`, container: 'Apple の container' },
};

// The name of the engine of a result file, by its CLI.
function engine(cli: string, lang: 'en' | 'ja') {
  if (cli === 'bacon') return 'bacon';
  if (cli === 'container') return words[lang].container;
  return 'Docker';
}

/** A table with a column for each result file. */
export function BenchTable({ lang = 'en' }: { lang?: 'en' | 'ja' }) {
  const w = words[lang];
  const results = load();
  if (!results.length) return null;
  const rows = results[0].tests.map((t) => ({ id: t.id, name: (lang === 'ja' && ja[t.id]) || t.name }));
  return (
    <div className="not-prose my-6 overflow-x-auto rounded-xl border">
      <table className="w-full text-sm">
        <thead className="bg-fd-muted/50">
          <tr>
            <th className="p-3 text-left font-medium">{w.test}</th>
            {results.map((r, i) => (
              <th key={i} className="p-3 text-right font-medium">
                {engine(r.cli, lang)}
                <div className="font-normal text-fd-muted-foreground">
                  {osName[r.os] ?? r.os} {r.arch}
                </div>
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((row) => (
            <tr key={row.id} className="border-t">
              <td className="p-3">{row.name}</td>
              {results.map((r, i) => (
                <td key={i} className="p-3 text-right tabular-nums">
                  {format(r.tests.find((t) => t.id === row.id))}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
      <div className="border-t p-3 text-xs text-fd-muted-foreground">
        {results.map((r, i) => (
          <div key={i}>
            {engine(r.cli, lang)} {r.version.match(/\d+\.\d+\.\d+(-\w+)?/)?.[0] ?? r.version}: {r.cpu},{' '}
            {Math.round(r.memoryMB / 1024)} GB,{' '}
            {w.median(r.runs)}, {r.date.slice(0, 10)}
          </div>
        ))}
      </div>
    </div>
  );
}
