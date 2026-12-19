import Link from 'next/link';
import { repoUrl } from '@/lib/shared';

const features = [
  {
    title: 'No Linux kernel',
    body: 'Guest programs run natively in user mode. Every system call, page fault and exception exits to the host process, which implements the Linux system call interface in Go.',
  },
  {
    title: 'Docker-compatible',
    body: 'bacon takes the commands of docker and serves the Docker Engine API: run, build, compose, exec, logs, volumes and networks work with the Docker CLI.',
  },
  {
    title: 'Windows, macOS, Linux',
    body: 'Windows Hypervisor Platform on ARM64 and x64, Hypervisor.framework on Apple Silicon, and KVM (or systrap without /dev/kvm) on x86-64 Linux.',
  },
  {
    title: 'Fork running containers',
    body: 'bacon fork copies a running container — processes, memory, open files and the writable layer — into a new one that continues from the same state: seed a database once, fork it for each test.',
  },
  {
    title: 'Built-in monitor',
    body: 'bacon ui shows the containers, their logs, process trees and graphs of CPU, memory, file I/O and network use, and the tray app keeps bacon at hand.',
  },
  {
    title: 'GPU, video and sound',
    body: 'Containers can use the host GPU (CUDA on Windows, Vulkan on macOS), hardware H.264 and HEVC codecs, and the sound devices of the host.',
  },
];

export default function HomePage() {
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
            href="/docs"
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
