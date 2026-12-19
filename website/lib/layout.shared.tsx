import type { BaseLayoutProps } from 'fumadocs-ui/layouts/shared';
import { appName, repoUrl } from './shared';
import { type Lang } from './i18n';
import { text } from './translations';

export function baseOptions(lang: string): BaseLayoutProps {
  const t = text[lang as Lang] ?? text.en;
  return {
    nav: {
      title: (
        <>
          <span aria-hidden>🥓</span>
          <span className="font-semibold">{appName}</span>
        </>
      ),
      url: `/${lang}`,
    },
    githubUrl: repoUrl,
    links: [
      { text: t.docs, url: `/${lang}/docs`, active: 'nested-url' },
      { text: t.releases, url: `${repoUrl}/releases`, external: true },
    ],
  };
}
