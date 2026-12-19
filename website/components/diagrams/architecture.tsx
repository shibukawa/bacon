import type { ReactNode } from 'react';

// Diagrams of where a container runs: Docker Desktop's Linux VM, a bacon
// container with a hypervisor, and one without. They are drawn with the
// colours of the page, so they follow light and dark.

type Lang = 'en' | 'ja';

const words = {
  en: {
    host: 'Windows / macOS',
    hostAny: 'Windows / macOS / Linux',
    dockerApp: 'Docker Desktop',
    vm: 'Linux VM — memory set aside for it',
    kernel: 'Linux kernel',
    container: 'container',
    hypervisor: 'hypervisor',
    hypervisors: 'hypervisor: WHP / Hypervisor.framework / KVM',
    serve: 'bacon serve — Docker Engine API',
    process: 'one process per container',
    goKernel: 'Linux system calls, in Go',
    partition: 'partition',
    program: 'Linux program, user mode',
    noKernel: 'no kernel',
    exit: 'system call, page fault → exit',
    noHv: 'no hypervisor',
    stub: 'stub process',
    native: 'guest code runs natively',
    trap: 'system call, fault → signal / exception',
    shared: 'shared memory',
  },
  ja: {
    host: 'Windows / macOS',
    hostAny: 'Windows / macOS / Linux',
    dockerApp: 'Docker Desktop',
    vm: 'Linux VM — メモリを先に確保',
    kernel: 'Linux カーネル',
    container: 'コンテナ',
    hypervisor: 'ハイパーバイザー',
    hypervisors: 'ハイパーバイザー: WHP / Hypervisor.framework / KVM',
    serve: 'bacon serve — Docker Engine API',
    process: 'コンテナごとに 1 プロセス',
    goKernel: 'Linux のシステムコール (Go)',
    partition: 'パーティション',
    program: 'Linux のプログラム (ユーザーモード)',
    noKernel: 'カーネルなし',
    exit: 'システムコール、ページフォルト → exit',
    noHv: 'ハイパーバイザーなし',
    stub: 'stub プロセス',
    native: 'ゲストのコードをそのまま実行',
    trap: 'システムコール、フォルト → シグナル / 例外',
    shared: '共有メモリ',
  },
} satisfies Record<Lang, Record<string, string>>;

type Tone = 'host' | 'plain' | 'accent' | 'muted' | 'kernel' | 'ghost';

function Box({
  x, y, w, h, tone = 'plain', label, sub, align = 'center',
}: {
  x: number; y: number; w: number; h: number; tone?: Tone; label?: ReactNode; sub?: ReactNode;
  align?: 'center' | 'top';
}) {
  const rect = {
    host: 'fill-fd-muted/40 stroke-fd-border',
    plain: 'fill-fd-card stroke-fd-border',
    accent: 'fill-fd-primary/15 stroke-fd-primary',
    muted: 'fill-fd-muted stroke-fd-border',
    kernel: 'fill-fd-muted-foreground/25 stroke-fd-muted-foreground',
    ghost: 'fill-transparent stroke-fd-muted-foreground',
  }[tone];
  const ty = align === 'top' ? y + 18 : y + h / 2 + (sub ? -4 : 5);
  return (
    <g>
      <rect
        x={x} y={y} width={w} height={h} rx={8}
        className={rect} strokeWidth={1.5} strokeDasharray={tone === 'ghost' ? '5 4' : undefined}
      />
      {label && (
        <text
          x={align === 'top' ? x + 12 : x + w / 2} y={ty} textAnchor={align === 'top' ? 'start' : 'middle'}
          className={tone === 'ghost' ? 'fill-fd-muted-foreground' : 'fill-fd-foreground'}
          fontSize={13} fontWeight={600}
        >
          {label}
        </text>
      )}
      {sub && (
        <text x={x + w / 2} y={ty + 16} textAnchor="middle" className="fill-fd-muted-foreground" fontSize={11}>
          {sub}
        </text>
      )}
    </g>
  );
}

function Arrow({ x1, y1, x2, y2, label, both = false }: {
  x1: number; y1: number; x2: number; y2: number; label?: string; both?: boolean;
}) {
  return (
    <g className="stroke-fd-primary fill-fd-primary">
      <line x1={x1} y1={y1} x2={x2} y2={y2} strokeWidth={2} markerEnd="url(#arrow)" markerStart={both ? 'url(#arrow)' : undefined} />
      {label && (
        <text x={(x1 + x2) / 2 + 8} y={(y1 + y2) / 2 + 4} fontSize={11} stroke="none" className="fill-fd-primary">
          {label}
        </text>
      )}
    </g>
  );
}

function Frame({ title, height, children }: { title: string; height: number; children: ReactNode }) {
  return (
    <figure className="not-prose my-6">
      <svg viewBox={`0 0 680 ${height}`} role="img" aria-label={title} className="w-full h-auto font-sans">
        <defs>
          <marker id="arrow" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse">
            <path d="M0,0 L10,5 L0,10 z" className="fill-fd-primary" />
          </marker>
        </defs>
        {children}
      </svg>
      <figcaption className="mt-2 text-center text-sm text-fd-muted-foreground">{title}</figcaption>
    </figure>
  );
}

/** Docker Desktop: containers share the kernel of one Linux VM. */
export function DockerDesktopDiagram({ lang = 'en', title }: { lang?: Lang; title: string }) {
  const t = words[lang];
  return (
    <Frame title={title} height={250}>
      <Box x={4} y={4} w={672} h={242} tone="host" label={t.host} align="top" />
      <Box x={20} y={40} w={150} h={140} label={t.dockerApp} />
      <Box x={186} y={40} w={474} h={140} tone="muted" label={t.vm} align="top" />
      {[0, 1, 2].map((i) => (
        <Box key={i} x={202 + i * 150} y={72} w={138} h={46} tone="accent" label={t.container} />
      ))}
      <Box x={202} y={128} w={442} h={40} tone="kernel" label={t.kernel} />
      <Box x={20} y={194} w={640} h={40} tone="kernel" label={t.hypervisor} />
    </Frame>
  );
}

/** bacon with a hypervisor: a partition per container, with no kernel in it. */
export function BaconDiagram({ lang = 'en', title }: { lang?: Lang; title: string }) {
  const t = words[lang];
  return (
    <Frame title={title} height={330}>
      <Box x={4} y={4} w={672} h={322} tone="host" label={t.hostAny} align="top" />
      <Box x={20} y={36} w={640} h={36} label={t.serve} />
      {[0, 1].map((i) => {
        const x = 20 + i * 328;
        return (
          <g key={i}>
            <Box x={x} y={86} w={312} h={64} tone="plain" label={i ? 'nginx@container' : 'postgres@container'} sub={t.goKernel} />
            <Box x={x} y={190} w={312} h={76} tone="muted" label={t.partition} align="top" />
            <Box x={x + 12} y={216} w={200} h={40} tone="accent" label={t.program} />
            <Box x={x + 222} y={216} w={78} h={40} tone="ghost" label={t.noKernel} />
            <Arrow x1={x + 112} y1={214} x2={x + 112} y2={152} label={i ? undefined : t.exit} />
          </g>
        );
      })}
      <Box x={20} y={278} w={640} h={36} tone="kernel" label={t.hypervisors} />
    </Frame>
  );
}

/** bacon without a hypervisor: guest code runs in a small stub process. */
export function StubDiagram({ lang = 'en', title }: { lang?: Lang; title: string }) {
  const t = words[lang];
  return (
    <Frame title={title} height={210}>
      <Box x={4} y={4} w={672} h={202} tone="host" label={t.hostAny} align="top" />
      <Box x={20} y={40} w={220} h={110} label="postgres@container" sub={t.goKernel} />
      <Box x={430} y={40} w={230} h={110} tone="muted" label={t.stub} align="top" />
      <Box x={442} y={70} w={206} h={40} tone="accent" label={t.program} />
      <text x={545} y={132} textAnchor="middle" fontSize={11} className="fill-fd-muted-foreground">{t.native}</text>
      <Arrow x1={426} y1={84} x2={244} y2={84} />
      {t.trap.split(' → ').map((line, i) => (
        <text key={i} x={335} y={60 + i * 14} textAnchor="middle" fontSize={11} className="fill-fd-primary">
          {i ? `→ ${line}` : line}
        </text>
      ))}
      <Arrow x1={246} y1={118} x2={424} y2={118} both />
      <text x={335} y={136} textAnchor="middle" fontSize={11} className="fill-fd-primary">{t.shared}</text>
      <Box x={20} y={162} w={640} h={34} tone="ghost" label={t.noHv} />
    </Frame>
  );
}
