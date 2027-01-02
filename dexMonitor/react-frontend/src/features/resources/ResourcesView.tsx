import type { ReactNode } from 'react';
import * as Tabs from '@radix-ui/react-tabs';
import {
  ARTICLES,
  PREVIEW_NOTICE,
  PROJECT_GITHUB,
  PROJECT_NAME,
  PROJECT_SUMMARY,
  type ResourceLink,
} from './content';
import { DEX_PROJECTS, type DexProject } from './dexEcosystem';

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

const PAGES = [
  { id: 'about', label: 'About', content: <AboutPage /> },
  { id: 'ecosystem', label: 'DEX Ecosystem', content: <EcosystemPage /> },
];

/** The Resources tab of the public monitor deployment. */
export function ResourcesView() {
  return (
    <div className="lg:flex-1 lg:min-h-0 lg:overflow-y-auto">
      <Tabs.Root defaultValue="about" className="max-w-5xl mx-auto flex flex-col gap-2 sm:gap-3 pb-3">
        <Tabs.List aria-label="Resources sections" className="flex gap-1">
          {PAGES.map(page => (
            <Tabs.Trigger
              key={page.id}
              value={page.id}
              className="text-sm font-semibold px-3 py-1 rounded-md border border-border cursor-pointer data-[state=active]:bg-surface data-[state=active]:text-text data-[state=inactive]:bg-transparent data-[state=inactive]:text-muted data-[state=inactive]:hover:text-text"
            >
              {page.label}
            </Tabs.Trigger>
          ))}
        </Tabs.List>
        {PAGES.map(page => (
          <Tabs.Content key={page.id} value={page.id} className="flex flex-col gap-2 sm:gap-3">{page.content}</Tabs.Content>
        ))}
      </Tabs.Root>
    </div>
  );
}
