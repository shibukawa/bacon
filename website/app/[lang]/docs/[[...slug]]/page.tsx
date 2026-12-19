import { source } from '@/lib/source';
import {
  DocsBody,
  DocsDescription,
  DocsPage,
  DocsTitle,
  EditOnGitHub,
  MarkdownCopyButton,
  ViewOptionsPopover,
} from 'fumadocs-ui/layouts/docs/page';
import { notFound } from 'next/navigation';
import { getMDXComponents } from '@/components/mdx';
import type { Metadata } from 'next';
import { createRelativeLink } from 'fumadocs-ui/mdx';
import { i18n } from '@/lib/i18n';
import { Footer } from '@/components/footer';
import { basePath, gitConfig, repoUrl } from '@/lib/shared';

export default async function Page(props: PageProps<'/[lang]/docs/[[...slug]]'>) {
  const { lang, slug } = await props.params;
  // /docs itself has no page: the guide is where the docs begin. A static
  // export cannot answer with a redirect, so the page sends the browser on.
  if (!slug?.length) return <GoTo href={`/${lang}/docs/guide/`} />;
  const page = source.getPage(slug, lang);
  if (!page) notFound();

  const { body: MDX, toc } = await page.data.load();
  const markdownUrl = `${basePath}/llms.mdx${page.url}.md`;
  const sourceUrl = `${repoUrl}/blob/${gitConfig.branch}/website/content/docs/${page.path}`;

  return (
    <DocsPage toc={toc} full={page.data.full}>
      <DocsTitle>{page.data.title}</DocsTitle>
      <DocsDescription className="mb-0">{page.data.description}</DocsDescription>
      <div className="flex flex-row gap-2 items-center border-b pb-6">
        <MarkdownCopyButton markdownUrl={markdownUrl} />
        <ViewOptionsPopover markdownUrl={markdownUrl} githubUrl={sourceUrl} />
      </div>
      <DocsBody>
        <MDX
          components={getMDXComponents({
            a: createRelativeLink(source, page),
          })}
        />
      </DocsBody>
      <EditOnGitHub href={sourceUrl.replace('/blob/', '/edit/')} />
      <Footer lang={lang} className="mt-8" />
    </DocsPage>
  );
}

export async function generateStaticParams() {
  return [...source.generateParams(), ...i18n.languages.map((lang) => ({ lang, slug: [] }))];
}

export async function generateMetadata(props: PageProps<'/[lang]/docs/[[...slug]]'>): Promise<Metadata> {
  const { lang, slug } = await props.params;
  const page = source.getPage(slug, lang);
  if (!page) return {};

  return {
    title: page.data.title,
    description: page.data.description,
  };
}

function GoTo({ href }: { href: string }) {
  const url = `${basePath}${href}`;
  return (
    <>
      <meta httpEquiv="refresh" content={`0; url=${url}`} />
      <script dangerouslySetInnerHTML={{ __html: `location.replace(${JSON.stringify(url)})` }} />
      <a href={url}>{url}</a>
    </>
  );
}
