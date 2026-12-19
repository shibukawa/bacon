import { Inter } from 'next/font/google';
import type { Metadata } from 'next';
import { RootProvider } from 'fumadocs-ui/provider/next';
import { i18nProvider } from 'fumadocs-ui/i18n';
import { i18n } from '@/lib/i18n';
import { translations } from '@/lib/translations';
import SearchDialog from '@/components/search';
import '../global.css';

const inter = Inter({
  subsets: ['latin'],
});

const descriptions: Record<string, { title: string; description: string }> = {
  en: {
    title: 'bacon — Linux containers without a Linux kernel',
    description:
      'A Docker-compatible container runtime that runs unmodified Linux programs without a Linux kernel, on Windows, macOS and Linux.',
  },
  ja: {
    title: 'bacon — Linux カーネルなしで動く Linux コンテナ',
    description:
      'Linux のプログラムをそのまま Linux カーネルなしで動かす Docker 互換のコンテナランタイム。Windows、macOS、Linux に対応。',
  },
};

export async function generateMetadata({ params }: LayoutProps<'/[lang]'>): Promise<Metadata> {
  const { lang } = await params;
  const d = descriptions[lang] ?? descriptions.en;
  return { title: { template: '%s | bacon', default: d.title }, description: d.description };
}

export function generateStaticParams() {
  return i18n.languages.map((lang) => ({ lang }));
}

export default async function Layout({ params, children }: LayoutProps<'/[lang]'>) {
  const { lang } = await params;
  return (
    <html lang={lang} className={inter.className} suppressHydrationWarning>
      <body className="flex flex-col min-h-screen">
        <RootProvider i18n={i18nProvider(translations, lang)} search={{ SearchDialog }}>
          {children}
        </RootProvider>
      </body>
    </html>
  );
}
