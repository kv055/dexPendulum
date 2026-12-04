import { cleanup, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it } from 'vitest';
import { ResourcesView } from './ResourcesView';
import { DEX_PROJECTS } from './dexEcosystem';
import { PROJECT_GITHUB } from './content';

describe('ResourcesView', () => {
  afterEach(cleanup);

  it('opens on the About page with the preview notice, GitHub link and articles placeholder', () => {
    render(<ResourcesView />);
    expect(screen.getByText(/public preview deployment of dexPendulum/)).toBeTruthy();
    const github = screen.getByRole('link', { name: PROJECT_GITHUB.label });
    expect(github.getAttribute('href')).toBe(PROJECT_GITHUB.href);
    expect(github.getAttribute('rel')).toContain('noopener');
    expect(screen.getByText('Coming soon.')).toBeTruthy();
  });

  it('lists every connected DEX with its channels on the DEX Ecosystem page', async () => {
    render(<ResourcesView />);
    await userEvent.click(screen.getByRole('tab', { name: 'DEX Ecosystem' }));

    for (const dex of DEX_PROJECTS) {
      const card = screen.getByRole('article', { name: dex.name });
      const channels = within(card).getByRole('list', { name: `${dex.name} channels` });
      expect(within(channels).getAllByRole('link')).toHaveLength(dex.channels.length);
      if (dex.github) {
        expect(within(card).getByRole('link', { name: dex.github.label }).getAttribute('href')).toBe(dex.github.href);
      } else {
        expect(within(card).getByText(dex.sourceNote ?? '')).toBeTruthy();
      }
    }
  });
});

describe('DEX_PROJECTS', () => {
  it('uses unique ids and https links only', () => {
    expect(new Set(DEX_PROJECTS.map(dex => dex.id)).size).toBe(DEX_PROJECTS.length);
    const hrefs = DEX_PROJECTS.flatMap(dex => [dex.website, ...(dex.github ? [dex.github] : []), ...dex.channels].map(link => link.href));
    for (const href of hrefs) expect(href).toMatch(/^https:\/\//);
  });

  it('gives every closed-source project a source note', () => {
    for (const dex of DEX_PROJECTS) expect(Boolean(dex.github) || Boolean(dex.sourceNote)).toBe(true);
  });
});
