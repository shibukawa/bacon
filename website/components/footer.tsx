import Link from 'next/link';
import { repoUrl } from '@/lib/shared';

const text = {
  en: {
    license: 'bacon is open source under the',
    oss: 'Open source software in bacon',
    anchor: 'open-source-software-in-bacon',
  },
  ja: {
    license: 'bacon のライセンスは',
    oss: 'bacon が使うオープンソースソフトウェア',
    anchor: 'bacon-が使うオープンソースソフトウェア',
  },
};

/** The license of bacon, at the bottom of every page. */
export function Footer({ lang, className = '' }: { lang: string; className?: string }) {
  const t = text[lang as keyof typeof text] ?? text.en;
  return (
    <footer className={`border-t py-6 text-center text-sm text-fd-muted-foreground ${className}`}>
      {t.license}{' '}
      <a href={`${repoUrl}/blob/main/LICENSE`} className="font-medium text-fd-foreground hover:underline">
        Apache License 2.0
      </a>
      {' · '}
      <Link href={`/${lang}/docs/build/#${t.anchor}`} className="hover:underline">
        {t.oss}
      </Link>
    </footer>
  );
}
