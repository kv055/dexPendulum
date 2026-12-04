import { useState, type ReactNode } from 'react';
import {
  ARTICLES,
  PREVIEW_NOTICE,
  PROJECT_GITHUB,
  PROJECT_NAME,
  PROJECT_SUMMARY,
  type ResourceLink,
} from './content';
import { DEX_PROJECTS, type DexProject } from './dexEcosystem';

type ResourcesPage = 'about' | 'ecosystem';

const PAGES: { id: ResourcesPage; label: string }[] = [
  { id: 'about', label: 'About' },
  { id: 'ecosystem', label: 'DEX Ecosystem' },
];

function ExternalLink({ link, className = '' }: { link: ResourceLink; className?: string }) {
  return (
    <a
      href={link.href}
      target="_blank"
      rel="noopener noreferrer"
      className={`text-blue hover:underline ${className}`}
    >
      {link.label}
    </a>
  );
}

function Card({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section className="bg-surface border border-border rounded-lg p-3 sm:p-4 flex flex-col gap-2">
      <h2 className="text-[0.7rem] uppercase tracking-widest font-semibold text-muted">{title}</h2>
      {children}
    </section>
  );
}

function AboutPage() {
  return (
    <>
      <Card title="Preview deployment">
        <p className="text-sm leading-relaxed">{PREVIEW_NOTICE}</p>
      </Card>

      <Card title={`What is ${PROJECT_NAME}?`}>
        {PROJECT_SUMMARY.map(paragraph => (
          <p key={paragraph} className="text-sm leading-relaxed">{paragraph}</p>
        ))}
        <p className="text-sm leading-relaxed">
          More information, the source code and setup instructions: <ExternalLink link={PROJECT_GITHUB} />
        </p>
      </Card>

      <Card title={ARTICLES.label}>
        <p className="text-sm leading-relaxed">{ARTICLES.description}</p>
        {ARTICLES.href
          ? <ExternalLink link={{ label: `Read the ${ARTICLES.label.toLowerCase()}`, href: ARTICLES.href }} className="text-sm" />
          : <p className="text-sm text-muted italic">Coming soon.</p>}
      </Card>
    </>
  );
}

function DexCard({ dex }: { dex: DexProject }) {
  return (
    <article
      aria-labelledby={`dex-${dex.id}`}
      className="bg-surface border border-border rounded-lg p-3 sm:p-4 flex flex-col gap-2"
    >
      <h3 id={`dex-${dex.id}`} className="text-base font-semibold">{dex.name}</h3>
      <p className="text-sm leading-relaxed">{dex.description}</p>
      <dl className="text-sm grid grid-cols-[auto_1fr] gap-x-3 gap-y-1">
        <dt className="text-muted">Website</dt>
        <dd><ExternalLink link={dex.website} /></dd>
        <dt className="text-muted">Source</dt>
        <dd>{dex.github ? <ExternalLink link={dex.github} /> : <span className="text-muted">{dex.sourceNote}</span>}</dd>
      </dl>
      <ul aria-label={`${dex.name} channels`} className="flex flex-wrap gap-1.5 mt-auto pt-1">
        {dex.channels.map(channel => (
          <li key={channel.href}>
            <a
              href={channel.href}
              target="_blank"
              rel="noopener noreferrer"
              className="inline-block text-xs px-2 py-0.5 rounded-md border border-border text-text hover:bg-bg"
            >
              {channel.label}
            </a>
          </li>
        ))}
      </ul>
    </article>
  );
}

function EcosystemPage() {
  return (
    <>
      <Card title="DEX Ecosystem">
        <p className="text-sm leading-relaxed">
          The peer-to-peer Bitcoin exchanges this monitor collects offers from, with links to their source
          code and their official community channels.
        </p>
      </Card>
      <div className="grid gap-2 sm:gap-3 md:grid-cols-2">
        {DEX_PROJECTS.map(dex => <DexCard key={dex.id} dex={dex} />)}
      </div>
    </>
  );
}

/** The Resources tab of the public monitor deployment. */
export function ResourcesView() {
  const [page, setPage] = useState<ResourcesPage>('about');

  return (
    <div className="lg:flex-1 lg:min-h-0 lg:overflow-y-auto">
      <div className="max-w-5xl mx-auto flex flex-col gap-2 sm:gap-3 pb-3">
        <div role="tablist" aria-label="Resources sections" className="flex gap-1">
          {PAGES.map(p => (
            <button
              key={p.id}
              type="button"
              role="tab"
              aria-selected={page === p.id}
              onClick={() => setPage(p.id)}
              className={`text-sm font-semibold px-3 py-1 rounded-md border border-border cursor-pointer
                ${page === p.id ? 'bg-surface text-text' : 'bg-transparent text-muted hover:text-text'}`}
            >
              {p.label}
            </button>
          ))}
        </div>
        {page === 'about' ? <AboutPage /> : <EcosystemPage />}
      </div>
    </div>
  );
}
