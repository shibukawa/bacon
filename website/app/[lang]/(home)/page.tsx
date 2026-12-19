import Link from 'next/link';
import { repoUrl } from '@/lib/shared';
import { Media } from '@/components/media';
import { i18n } from '@/lib/i18n';

const features = [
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
    title: 'Names, HTTPS and devices',
    body: 'NAME.bacon.local with certificates, the host GPU (CUDA, Vulkan), hardware video codecs and sound, depending on the system.',
  },
];

export function generateStaticParams() {
  return i18n.languages.map((lang) => ({ lang }));
}

export default async function HomePage({ params }: PageProps<'/[lang]'>) {
  const { lang } = await params;
  return (
    <main className="flex flex-1 flex-col">
      <section className="flex flex-col items-center gap-6 px-6 pt-20 pb-16 text-center">
        <div className="text-6xl" aria-hidden>
          🥓
        </div>
        <h1 className="text-4xl font-bold tracking-tight sm:text-5xl">bacon</h1>
        <p className="max-w-2xl text-lg text-fd-muted-foreground">
          A Docker-compatible container runtime that runs unmodified Linux programs{' '}
          <strong className="text-fd-foreground">without a Linux kernel</strong>, on ARM64 and x86-64.
        </p>
        <div className="flex flex-wrap justify-center gap-3">
          <Link
            href={`/${lang}/docs/guide`}
            className="rounded-full bg-fd-primary px-5 py-2.5 font-medium text-fd-primary-foreground transition-opacity hover:opacity-90"
          >
            Get started
          </Link>
          <a
            href={`${repoUrl}/releases`}
            className="rounded-full border px-5 py-2.5 font-medium transition-colors hover:bg-fd-accent"
          >
            Download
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
        <Media name="map" alt="The service map of bacon ui: requests move between the containers of a compose project" />
        <p className="mt-3 text-center text-sm text-fd-muted-foreground">
          <code>bacon ui</code> shows requests between containers as they happen, from OpenTelemetry or from
          HTTP that bacon sees.
        </p>
      </section>
      <section className="mx-auto grid w-full max-w-5xl gap-4 px-6 pb-20 sm:grid-cols-2 lg:grid-cols-3">
        {features.map((f) => (
          <div key={f.title} className="rounded-xl border bg-fd-card p-5">
            <h2 className="mb-2 font-semibold">{f.title}</h2>
            <p className="text-sm text-fd-muted-foreground">{f.body}</p>
          </div>
        ))}
      </section>
    </main>
  );
}
