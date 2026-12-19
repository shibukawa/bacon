import { defineI18n } from 'fumadocs-core/i18n';

// Pages are written in English first; a page without `page.ja.mdx` is shown in
// English under /ja as well. With a static export there is no proxy, so every
// URL carries its language (/en/docs, /ja/docs).
export const i18n = defineI18n({
  defaultLanguage: 'en',
  languages: ['en', 'ja'],
  parser: 'dot',
});

export type Lang = (typeof i18n.languages)[number];
