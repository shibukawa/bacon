import Link from 'next/link';
import type { ReactNode } from 'react';
import { repoUrl } from '@/lib/shared';
import { Media } from '@/components/media';
import { i18n, type Lang } from '@/lib/i18n';

interface Text {
  lead: ReactNode;
  start: string;
  download: string;
  mapAlt: string;
  mapCaption: ReactNode;
  features: { title: string; body: string }[];
}

const text: Record<Lang, Text> = {
  en: {
    lead: (
      <>
        A Docker-compatible container runtime that runs unmodified Linux programs{' '}
        <strong className="text-fd-foreground">without a Linux kernel</strong>, on ARM64 and x86-64.
      </>
    ),
    start: 'Get started',
    download: 'Download',
    mapAlt: 'The service map of bacon ui: requests move between the containers of a compose project',
    mapCaption: (
      <>
        <code>bacon ui</code> shows requests between containers as they happen, from OpenTelemetry or from HTTP
        that bacon sees.
      </>
    ),
    features: [
      {
        title: 'No Linux kernel',
        body: 'Programs run natively in user mode in a partition of the hypervisor. Every system call and page fault exits to bacon, which implements Linux in Go.',
      },
      {
        title: 'Docker-compatible',
        body: 'bacon takes the commands of docker and serves the Docker Engine API: run, build, compose, volumes, networks, health checks, Dev Containers, Testcontainers.',
      },
      {
        title: 'Also without a hypervisor',
        body: 'Where none can be used (GitHub runners, WSL2 on Arm, cloud VMs), the same code runs guest programs in stub processes.',
      },
      {
        title: 'Fork running containers',
        body: 'bacon fork copies a container with its processes and memory. Seed a database once and give each Go test its own copy with bacontest.',
      },
      {
        title: 'See every request',
        body: 'bacon ui shows containers, logs, traces from OpenTelemetry and HTTP between services, on a map of the project.',
      },
      {
        title: 'Names and HTTPS',
        body: 'Containers can be reached by name at NAME.bacon.local, also over HTTPS with certificates of a local CA. Windows, macOS and Linux.',
      },
      {
        title: 'GPU, video and sound',
        body: 'Containers can use the host GPU (CUDA, Vulkan), its hardware video codecs and the sound devices, depending on the system.',
      },
      {
        title: 'Images take less disk',
        body: 'Image layers are stored compressed, in blocks of 64 KB with misa77, in a half to a third of the space. Containers start and read files about as fast. Nothing to set up.',
      },
    ],
  },
  ja: {
    lead: (
      <>
        Linux のプログラムを、そのまま <strong className="text-fd-foreground">Linux カーネルなしで</strong>
        動かす Docker 互換のコンテナランタイム。ARM64 と x86-64 に対応。
      </>
    ),
    start: 'はじめる',
    download: 'ダウンロード',
    mapAlt: 'bacon ui のサービスマップ。compose のプロジェクトのコンテナの間をリクエストが行き来する',
    mapCaption: (
      <>
        <code>bacon ui</code> は、コンテナの間のリクエストをその場で見せる。元になるのは OpenTelemetry と、bacon
        が見た HTTP である。
      </>
    ),
    features: [
      {
        title: 'Linux カーネルなし',
        body: 'プログラムはハイパーバイザーのパーティションの中で、ユーザーモードのままそのまま動く。システムコールとページフォルトはすべて bacon に戻り、Go で書いた Linux が答える。',
      },
      {
        title: 'Docker 互換',
        body: 'docker のコマンドを受け付け、Docker Engine API を出す。run、build、compose、ボリューム、ネットワーク、ヘルスチェック、Dev Containers、Testcontainers が使える。',
      },
      {
        title: 'ハイパーバイザーなしでも',
        body: '使えない環境 (GitHub のランナー、Arm の WSL2、クラウドの VM) では、同じコードがゲストのプログラムを stub プロセスの中で動かす。',
      },
      {
        title: '動いているコンテナを fork',
        body: 'bacon fork は、コンテナをプロセスとメモリごと写す。データベースを一度だけ用意し、bacontest で Go のテストごとに写しを渡せる。',
      },
      {
        title: 'リクエストが見える',
        body: 'bacon ui は、コンテナ、ログ、OpenTelemetry のトレース、サービスの間の HTTP を、プロジェクトの地図の上に見せる。',
      },
      {
        title: '名前と HTTPS',
        body: 'コンテナに NAME.bacon.local の名前で届くようにできる。ローカルの認証局の証明書で HTTPS も使える。Windows、macOS、Linux に対応。',
      },
      {
        title: 'GPU、ビデオ、サウンド',
        body: 'コンテナからホストの GPU (CUDA、Vulkan)、ハードウェアのビデオコーデック、サウンドが使える。使えるものはシステムによる。',
      },
      {
        title: 'イメージのディスクが小さい',
        body: 'イメージの層は misa77 で 64 KB ずつ圧縮して保存し、ディスクの消費は 1/2〜1/3 になる。コンテナの起動やファイルの読み込みの速さはほぼ変わらない。設定は要らない。',
      },
    ],
  },
};

export function generateStaticParams() {
  return i18n.languages.map((lang) => ({ lang }));
}

export default async function HomePage({ params }: PageProps<'/[lang]'>) {
  const { lang } = await params;
  const t = text[lang as Lang] ?? text.en;
  return (
    <main className="flex flex-1 flex-col">
      <section className="flex flex-col items-center gap-6 px-6 pt-20 pb-16 text-center">
        <div className="text-6xl" aria-hidden>
          🥓
        </div>
        <h1 className="text-4xl font-bold tracking-tight sm:text-5xl">bacon</h1>
        <p className="max-w-2xl text-lg text-fd-muted-foreground">{t.lead}</p>
        <div className="flex flex-wrap justify-center gap-3">
          <Link
            href={`/${lang}/docs/guide`}
            className="rounded-full bg-fd-primary px-5 py-2.5 font-medium text-fd-primary-foreground transition-opacity hover:opacity-90"
          >
            {t.start}
          </Link>
          <a
            href={`${repoUrl}/releases`}
            className="rounded-full border px-5 py-2.5 font-medium transition-colors hover:bg-fd-accent"
          >
            {t.download}
          </a>
          <a href={repoUrl} className="rounded-full border px-5 py-2.5 font-medium transition-colors hover:bg-fd-accent">
            GitHub
          </a>
        </div>
        <pre className="mt-4 w-full max-w-xl overflow-x-auto rounded-xl border bg-fd-card p-4 text-left text-sm">
          <code>{`bacon run --rm -it alpine sh
bacon run -d --name web -p 8080:80 nginx:alpine
bacon compose up
bacon fork --name copy -p 0:5432 pg
bacon ui`}</code>
        </pre>
      </section>
      <section className="mx-auto w-full max-w-5xl px-6 pb-16">
        <Media name="map" alt={t.mapAlt} />
        <p className="mt-3 text-center text-sm text-fd-muted-foreground">{t.mapCaption}</p>
      </section>
      <section className="mx-auto grid w-full max-w-6xl gap-4 px-6 pb-20 sm:grid-cols-2 lg:grid-cols-4">
        {t.features.map((f) => (
          <div key={f.title} className="rounded-xl border bg-fd-card p-5">
            <h2 className="mb-2 font-semibold">{f.title}</h2>
            <p className="text-sm text-fd-muted-foreground">{f.body}</p>
          </div>
        ))}
      </section>
    </main>
  );
}
