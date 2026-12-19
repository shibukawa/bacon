import type { ReactNode } from 'react';

// Diagrams of where a container runs: Docker Desktop's Linux VM, a bacon
// container with a hypervisor, and one without. All three have the same
// layers, so that they can be compared row by row: programs on top, then what
// answers their system calls, the hypervisor, and the host OS at the bottom.
// The app that serves the Docker API (Docker Desktop, bacon serve) stands on
// the host OS at the left. They are drawn with the colours of the page, so
// they follow light and dark.

type Lang = 'en' | 'ja';

const words = {
  en: {
    host: 'host OS: Windows / macOS',
    hostAny: 'host OS: Windows / macOS / Linux',
    dockerApp: 'Docker Desktop',
    serve: 'bacon serve',
    appSub: 'Engine API, UI',
    vm: 'Linux VM',
    container: 'container',
    kernel: 'Linux kernel',
    hypervisor: 'hypervisor',
    hypervisors: 'hypervisor: WHP / Hypervisor.framework / KVM',
    program: 'Linux program',
    inPartition: 'user mode, in a partition with no kernel',
    inStub: 'runs natively in a stub process',
    emulation: 'Linux kernel emulation, in Go',
    exit: 'system call, page fault → exit',
    trap: 'system call, fault → signal / exception',
    noHv: 'no hypervisor',
    syscall: 'Linux system call',
    translated: 'translated → calls to the host OS',
  },
  ja: {
    host: 'ホスト OS: Windows / macOS',
    hostAny: 'ホスト OS: Windows / macOS / Linux',
    dockerApp: 'Docker Desktop',
    serve: 'bacon serve',
    appSub: 'Engine API、UI',
    vm: 'Linux VM',
    container: 'コンテナ',
    kernel: 'Linux カーネル',
    hypervisor: 'ハイパーバイザー',
    hypervisors: 'ハイパーバイザー: WHP / Hypervisor.framework / KVM',
    program: 'Linux のプログラム',
    inPartition: 'ユーザーモード、カーネルのないパーティション',
    inStub: 'stub プロセスの中でそのまま実行',
    emulation: 'Linux カーネルのエミュレーション (Go)',
    exit: 'システムコール、ページフォルト → exit',
    trap: 'システムコール、フォルト → シグナル / 例外',
    noHv: 'ハイパーバイザーなし',
    syscall: 'Linux のシステムコール',
    translated: '変換 → ホスト OS の呼び出し',
  },
} satisfies Record<Lang, Record<string, string>>;

type Tone = 'plain' | 'accent' | 'muted' | 'kernel' | 'host' | 'ghost';

function Box({
  x, y, w, h, tone = 'plain', label, sub, align = 'center',
}: {
  x: number; y: number; w: number; h: number; tone?: Tone; label?: ReactNode; sub?: ReactNode;
  align?: 'center' | 'top';
}) {
  const rect = {
    plain: 'fill-fd-card stroke-fd-border',
    accent: 'fill-fd-primary/15 stroke-fd-primary',
    muted: 'fill-fd-muted/60 stroke-fd-border',
    kernel: 'fill-fd-muted-foreground/20 stroke-fd-muted-foreground',
    host: 'fill-fd-muted-foreground/35 stroke-fd-muted-foreground',
    ghost: 'fill-transparent stroke-fd-muted-foreground',
  }[tone];
  const ty = align === 'top' ? y + 18 : y + h / 2 + (sub ? -3 : 5);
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

function Arrow({ x, y1, y2, label }: { x: number; y1: number; y2: number; label?: string }) {
  return (
    <g className="stroke-fd-primary fill-fd-primary">
      <line x1={x} y1={y1} x2={x} y2={y2} strokeWidth={2} markerEnd="url(#arrow)" />
      {label && (
        <text x={x + 8} y={(y1 + y2) / 2 + 4} fontSize={11} stroke="none" className="fill-fd-primary">
          {label}
        </text>
      )}
    </g>
  );
}

function Frame({ title, children }: { title: string; children: ReactNode }) {
  return (
    <figure className="not-prose my-6">
      <svg viewBox="0 0 680 300" role="img" aria-label={title} className="w-full h-auto font-sans">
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

// The rows, the same in each diagram.
const row = {
  program: { y: 34, h: 56 }, // programs
  kernel: { y: 122, h: 56 }, // what answers their system calls
  hv: { y: 200, h: 38 }, // the hypervisor
  host: { y: 250, h: 40 }, // the host OS
};
const left = { x: 8, w: 150 }; // Docker Desktop, bacon serve
const right = { x: 170, w: 502 };
const columns = (n: number, gap = 12) => {
  const w = (right.w - gap * (n - 1)) / n;
  return Array.from({ length: n }, (_, i) => ({ x: right.x + i * (w + gap), w }));
};

function App({ label, sub }: { label: string; sub: string }) {
  return <Box x={left.x} y={row.program.y} w={left.w} h={row.hv.y + row.hv.h - row.program.y} label={label} sub={sub} />;
}

function Host({ label }: { label: string }) {
  return <Box x={left.x} y={row.host.y} w={right.x + right.w - left.x} h={row.host.h} tone="host" label={label} />;
}

/** Docker Desktop: containers share the kernel of one Linux VM. */
export function DockerDesktopDiagram({ lang = 'en', title }: { lang?: Lang; title: string }) {
  const t = words[lang];
  return (
    <Frame title={title}>
      <Box x={right.x} y={6} w={right.w} h={row.kernel.y + row.kernel.h + 10 - 6} tone="muted" />
      <text x={right.x + right.w - 12} y={22} textAnchor="end" fontSize={12} fontWeight={600} className="fill-fd-muted-foreground">
        {t.vm}
      </text>
      {columns(3).map((c, i) => (
        <Box key={i} x={c.x + 8} y={row.program.y} w={c.w - 16} h={row.program.h} tone="accent" label={t.container} />
      ))}
      {columns(3).map((c, i) => (
        <Arrow key={i} x={c.x + 36} y1={row.program.y + row.program.h + 2} y2={row.kernel.y - 2} label={i ? undefined : t.syscall} />
      ))}
      <Box x={right.x + 8} y={row.kernel.y} w={right.w - 16} h={row.kernel.h} tone="kernel" label={t.kernel} />
      <Box x={right.x} y={row.hv.y} w={right.w} h={row.hv.h} tone="kernel" label={t.hypervisor} />
      <App label={t.dockerApp} sub={t.appSub} />
      <Host label={t.host} />
    </Frame>
  );
}

/** From the emulation of each container down to the host OS, over the row below it. */
function Translated({ t }: { t: (typeof words)[Lang] }) {
  return columns(2).map((c, i) => (
    <g key={i}>
      <Arrow x={c.x + 28} y1={row.kernel.y + row.kernel.h + 2} y2={row.host.y - 2} />
      {!i && (
        <text x={c.x + 36} y={row.hv.y - 7} fontSize={11} className="fill-fd-primary">
          {t.translated}
        </text>
      )}
    </g>
  ));
}

function BaconColumns({ t, partition }: { t: (typeof words)[Lang]; partition: boolean }) {
  return columns(2).map((c, i) => {
    const name = i ? 'nginx' : 'postgres';
    return (
      <g key={i}>
        <Box
          x={c.x} y={row.program.y} w={c.w} h={row.program.h} tone="accent"
          label={`${t.program}: ${name}`} sub={partition ? t.inPartition : t.inStub}
        />
        <Arrow
          x={c.x + 28} y1={row.program.y + row.program.h + 2} y2={row.kernel.y - 2}
          label={i ? undefined : partition ? t.exit : t.trap}
        />
        <Box x={c.x} y={row.kernel.y} w={c.w} h={row.kernel.h} label={`${name}@container`} sub={t.emulation} />
      </g>
    );
  });
}

/** bacon with a hypervisor: a partition per container, with no kernel in it. */
export function BaconDiagram({ lang = 'en', title }: { lang?: Lang; title: string }) {
  const t = words[lang];
  return (
    <Frame title={title}>
      <BaconColumns t={t} partition />
      <Box x={right.x} y={row.hv.y} w={right.w} h={row.hv.h} tone="kernel" label={t.hypervisors} />
      <Translated t={t} />
      <App label={t.serve} sub={t.appSub} />
      <Host label={t.hostAny} />
    </Frame>
  );
}

/** bacon without a hypervisor: guest code runs in a stub process. */
export function StubDiagram({ lang = 'en', title }: { lang?: Lang; title: string }) {
  const t = words[lang];
  return (
    <Frame title={title}>
      <BaconColumns t={t} partition={false} />
      <Box x={right.x} y={row.hv.y} w={right.w} h={row.hv.h} tone="ghost" label={t.noHv} />
      <Translated t={t} />
      <App label={t.serve} sub={t.appSub} />
      <Host label={t.hostAny} />
    </Frame>
  );
}
