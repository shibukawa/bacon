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
        <strong className="text-fd-foreground">without a Linux kernel</strong>, on ARM64 and x86-64. Android runs too.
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
        title: 'No Linux kernel, little memory',
        body: 'There is no VM to boot and no kernel holding memory. A container takes only what its programs use, and memory they free goes back to your computer.',
      },
      {
        title: 'Works like Docker',
        body: 'Use docker, docker compose, Dev Containers and Testcontainers as they are: bacon serves the Docker Engine API.',
      },
      {
        title: 'Runs anywhere',
        body: 'Also where no hypervisor can be used, such as GitHub Actions runners, WSL2 on Arm and cloud VMs: the same containers run as they are.',
      },
      {
        title: 'Database tests in parallel',
        body: 'Fork a running container, memory and all, in well under a second. Tests that change the database each get their own copy and run in parallel without getting in each other\'s way.',
      },
      {
        title: 'See every request',
        body: 'bacon ui shows your containers, their logs, and the requests between them on a map, from OpenTelemetry or plain HTTP.',
      },
      {
        title: 'Names and HTTPS',
        body: 'Reach containers by name, such as web.bacon.local, also over HTTPS with trusted certificates. Windows, macOS and Linux.',
      },
      {
        title: 'GPU, video and sound',
        body: 'Containers can use the GPU of your computer (CUDA, Vulkan), its hardware video codecs and its sound, depending on the system.',
      },
      {
        title: 'Images take less disk',
        body: 'Images are stored compressed, in a half to a third of the space. They are plain files, not a virtual disk that grows and does not shrink back by itself as with WSL2: remove images and the space is free at once.',
      },
    ],
  },
  ja: {
    lead: (
      <>
        Linux のプログラムを、そのまま <strong className="text-fd-foreground">Linux カーネルなしで</strong>
        動かす Docker 互換のコンテナランタイム。ARM64 と x86-64 に対応し、Android も動く。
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
        title: 'Linux カーネルなしで省メモリ',
        body: '起動する VM も、メモリを抱えるカーネルもない。コンテナが使うのはプログラムが使う分だけで、解放したメモリは数秒でパソコンへ返る。',
      },
      {
        title: 'Docker と同じように使える',
        body: 'docker、docker compose、Dev Containers、Testcontainers がそのまま使える。bacon が Docker Engine API を受け持つ。',
      },
      {
        title: 'どこでも動く',
        body: 'GitHub Actions のランナー、Arm の WSL2、クラウドの VM のようにハイパーバイザーが使えない環境でも、同じコンテナがそのまま動く。',
      },
      {
        title: 'DB のテストも並列に',
        body: '動いているコンテナをメモリごと 1 秒もかけずに fork できる。データを書き換えるテストも、それぞれ自分の写しを使うので、互いに邪魔せず並列に動く。',
      },
      {
        title: 'リクエストが見える',
        body: 'bacon ui で、コンテナとそのログ、コンテナの間のリクエストを地図の上で見られる。OpenTelemetry でも、ふつうの HTTP でも。',
      },
      {
        title: '名前と HTTPS',
        body: 'web.bacon.local のような名前でコンテナに届き、信頼された証明書で HTTPS も使える。Windows、macOS、Linux に対応。',
      },
      {
        title: 'GPU、ビデオ、サウンド',
        body: 'コンテナからパソコンの GPU (CUDA、Vulkan)、ハードウェアのビデオコーデック、サウンドが使える。使えるものはシステムによる。',
      },
      {
        title: 'イメージのディスクが小さい',
        body: 'イメージは圧縮して保存し、ディスクは 1/2〜1/3 で済む。WSL2 のように仮想ディスクが膨らんだまま戻らないことはなく、ただのファイルなので、イメージを消せばすぐ空く。',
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
