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

/** A table with a column for each result file. */
export function BenchTable() {
  const results = load();
  if (!results.length) return null;
  const rows = results[0].tests.map((t) => ({ id: t.id, name: t.name }));
  return (
    <div className="not-prose my-6 overflow-x-auto rounded-xl border">
      <table className="w-full text-sm">
        <thead className="bg-fd-muted/50">
          <tr>
            <th className="p-3 text-left font-medium">Test</th>
            {results.map((r, i) => (
              <th key={i} className="p-3 text-right font-medium">
                {r.cli === 'bacon' ? 'bacon' : 'Docker'}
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
            {r.cli} {r.version.split(' ').slice(0, 2).join(' ')}: {r.cpu}, {Math.round(r.memoryMB / 1024)} GB, median of{' '}
            {r.runs} runs, {r.date.slice(0, 10)}
          </div>
        ))}
      </div>
    </div>
  );
}
