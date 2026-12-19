import { uiTranslations } from 'fumadocs-ui/i18n';
import { ja } from '@fumadocs/language/ja';
import { i18n } from './i18n';

export const translations = i18n
  .translations()
  .extend(uiTranslations())
  .preset('ja', ja())
  .add({
    en: { displayName: 'English' },
    ja: { displayName: '日本語' },
  });

/** Text of the site itself (navigation, landing page), per language. */
export const text = {
  en: {
    docs: 'Docs',
    releases: 'Releases',
  },
  ja: {
    docs: 'ドキュメント',
    releases: 'リリース',
  },
} as const;
