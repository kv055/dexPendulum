import type { ResourceLink } from './content';

/**
 * The DEXs dexMonitor collects offers from, with their official channels.
 * Links were taken from each project's own website (checked 2026-11-27).
 */
export interface DexProject {
  id: string;
  name: string;
  description: string;
  website: ResourceLink;
  /** Source code. Undefined for closed-source projects; see `sourceNote`. */
  github?: ResourceLink;
  sourceNote?: string;
  channels: readonly ResourceLink[];
}

const BISQ_CHANNELS: readonly ResourceLink[] = [
  { label: 'Forum', href: 'https://bisq.community' },
  { label: 'Matrix', href: 'https://bisq.chat' },
  { label: 'Telegram', href: 'https://t.me/bisq_p2p' },
  { label: 'X', href: 'https://x.com/bisq_network' },
  { label: 'Reddit', href: 'https://www.reddit.com/r/bisq' },
  { label: 'Blog', href: 'https://bisq.network/blog' },
];

export const DEX_PROJECTS: readonly DexProject[] = [
  {
    id: 'bisq',
    name: 'Bisq',
    description:
      'Open-source desktop exchange running over Tor. Both traders lock a security deposit in a 2-of-2 ' +
      'multisig escrow, and disputes go to mediators and arbitrators. Governed by the Bisq DAO.',
    website: { label: 'bisq.network', href: 'https://bisq.network' },
    github: { label: 'bisq-network/bisq', href: 'https://github.com/bisq-network/bisq' },
    channels: BISQ_CHANNELS,
  },
  {
    id: 'bisq2',
    name: 'Bisq 2 · Bisq Easy',
    description:
      'The next-generation Bisq app. Its Bisq Easy protocol is aimed at new users: buyers need no ' +
      'security deposit, and sellers back their offers with reputation instead.',
    website: { label: 'bisq.network', href: 'https://bisq.network' },
    github: { label: 'bisq-network/bisq2', href: 'https://github.com/bisq-network/bisq2' },
    channels: BISQ_CHANNELS,
  },
  {
    id: 'robosats',
    name: 'RoboSats',
    description:
      'Tor-only Lightning exchange with no KYC. Lightning hold invoices act as fidelity bonds and escrow, ' +
      'and every trade uses a fresh robot identity generated from a garage key.',
    website: { label: 'learn.robosats.org', href: 'https://learn.robosats.org' },
    github: { label: 'RoboSats/robosats', href: 'https://github.com/RoboSats/robosats' },
    channels: [
      { label: 'Telegram', href: 'https://t.me/robosats' },
      { label: 'Reddit', href: 'https://reddit.com/r/robosats' },
      { label: 'Docs', href: 'https://learn.robosats.org/docs/access' },
    ],
  },
  {
    id: 'mostro',
    name: 'Mostro',
    description:
      'A protocol for peer-to-peer Lightning trading over Nostr. Independent node operators act as escrow, ' +
      "holding the seller's sats in a hold invoice until the fiat payment is confirmed.",
    website: { label: 'mostro.network', href: 'https://mostro.network' },
    github: { label: 'MostroP2P/mostro', href: 'https://github.com/MostroP2P/mostro' },
    channels: [
      { label: 'Telegram', href: 'https://t.me/MostroP2P' },
      { label: 'Nostr', href: 'https://primal.net/p/npub1m0str0d7z2ww8rdh20t2n9lx520xjwhaq24p68umqp06wwrwtsnqen40un' },
      { label: 'Community', href: 'https://mostro.community' },
      { label: 'Docs', href: 'https://mostro.network/docs-english/' },
      { label: 'Network stats', href: 'https://mostro.world' },
    ],
  },
  {
    id: 'hodlhodl',
    name: 'Hodl Hodl',
    description:
      'Non-custodial web exchange. Each contract gets its own multisig escrow address: the seller funds it, ' +
      'the buyer pays off-platform, and the seller releases the bitcoin.',
    website: { label: 'hodlhodl.com', href: 'https://hodlhodl.com' },
    sourceNote: 'Closed source; public API docs at hodlhodl.com/api/docs.',
    channels: [
      { label: 'Telegram', href: 'https://t.me/HodlHodl' },
      { label: 'X', href: 'https://twitter.com/hodlhodl' },
      { label: 'Nostr', href: 'https://primal.net/p/npub1yul83qxn35u607er3m7039t6rddj06qezfagfqlfw4qk5z5slrfqu8ncdu' },
      { label: 'Reddit', href: 'https://www.reddit.com/r/hodlhodl/' },
      { label: 'YouTube', href: 'https://www.youtube.com/hodlhodl' },
      { label: 'Medium', href: 'https://hodlhodl.medium.com/' },
      { label: 'Blog', href: 'https://hodlhodl.com/blog' },
      { label: 'API docs', href: 'https://hodlhodl.com/api/docs' },
    ],
  },
  {
    id: 'peach',
    name: 'Peach',
    description:
      'Mobile and web app without registration. The bitcoin is locked in a 2-of-2 multisig escrow while ' +
      "the buyer pays the seller's chosen payment method directly.",
    website: { label: 'peachbitcoin.com', href: 'https://peachbitcoin.com' },
    github: { label: 'Peach2Peach', href: 'https://github.com/Peach2Peach' },
    channels: [
      { label: 'Telegram', href: 'https://t.me/+vhBVLv6zoLgyYjlk' },
      { label: 'Discord', href: 'https://discord.gg/ypeHz3SW54' },
      { label: 'X', href: 'https://x.com/peachbitcoin' },
      { label: 'Nostr', href: 'https://snort.social/p/npub15369wu3wzzar5fclhecyqfv683x69n6nhlg7rxqnsg2dydgxflpq3apswl' },
      { label: 'YouTube', href: 'https://www.youtube.com/@peachbitcoin' },
      { label: 'Instagram', href: 'https://www.instagram.com/peachbitcoin/' },
      { label: 'Blog', href: 'https://peachbitcoin.com/blog/' },
      { label: 'API docs', href: 'https://docs.peachbitcoin.com' },
    ],
  },
];
