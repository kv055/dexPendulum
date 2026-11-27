/**
 * Copy and links for the Resources tab. Edit text and URLs here; the view in
 * ResourcesView.tsx only lays this data out.
 */

export interface ResourceLink {
  label: string;
  href: string;
}

/** Name this deployment goes by on the Resources page. */
export const DEPLOYMENT_NAME = 'dex Monitor';

export const PROJECT_NAME = 'dexPendulum';

export const PROJECT_GITHUB: ResourceLink = {
  label: 'dexPendulum on GitHub',
  href: 'https://github.com/kv055/dexPendulum',
};

export const PREVIEW_NOTICE =
  `${DEPLOYMENT_NAME} is a public preview deployment of ${PROJECT_NAME}. It runs only the market ` +
  'monitoring and statistics parts of the stack: no accounts, no login and no trading. Everything you ' +
  'see here is read-only market data.';

export const PROJECT_SUMMARY: readonly string[] = [
  `${PROJECT_NAME} is an open-source stack for monitoring and trading the price gap between ` +
    'peer-to-peer Bitcoin exchanges (DEXs) and centralised exchanges (CEXs).',
  'It collects live offers from the DEXs listed under DEX Ecosystem, prices each one against CEX order ' +
    'books including trading, withdrawal, on-chain and hedging costs, and records how offers and their ' +
    'premiums develop over time. The full deployment can also take qualifying offers.',
];

/**
 * Long-form writing about dexPendulum. Leave `href` undefined until the
 * publication exists; the page then shows the entry as "coming soon".
 */
export const ARTICLES: { label: string; description: string; href?: string } = {
  label: 'Articles',
  description: `Write-ups that explain how ${PROJECT_NAME} works, the ideas behind it and what the data shows.`,
  href: undefined,
};
