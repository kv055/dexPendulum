import { useState } from 'react';
import { zodResolver } from '@hookform/resolvers/zod';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useForm } from 'react-hook-form';
import { z } from '../../shared/zod';
import { perform, type Report } from '../../shared/actionReport';
import { lndChannelPresetsQuery, lndWalletQuery } from '../../shared/queries';
import { useAction } from '../../shared/queryClient';
import { useConfirm } from '../../shared/useConfirm';
import type { LNDWalletChannelSummary, LNDWalletStatus, TradingAccount } from '../../types';
import {
  closeLNDChannel,
  createLNDWalletAddress,
  fetchLNDWalletState,
  initLNDWallet,
  openLNDChannel,
  updateAccount,
} from '../../utils/api';
import { CollapsibleSection } from './AccountDetailPrimitives';
import { useAccountsPanel, useViewState } from './accountsPanel';
import {
  compactButtonCls,
  compactInputCls,
  compactPrimaryButtonCls,
  formatDate,
  formatFileSize,
  formatSats,
  truncatePubkey,
} from './accountFormat';
import { BackupField, EyeButton, SecretItem, SecretRevealValue } from './accountUi';

const CHANNEL_HEALTH: Record<string, { label: string; cls: string }> = {
  healthy: { label: 'Healthy', cls: 'border-green/40 bg-green/10 text-green' },
  inactive: { label: 'Inactive', cls: 'border-red/40 bg-red/10 text-red' },
  low_outbound: { label: 'Low outbound', cls: 'border-yellow/40 bg-yellow/10 text-yellow' },
};

export function LndWalletSections({ account }: { account: TradingAccount }) {
  const queryClient = useQueryClient();
  const { reload } = useAccountsPanel();
  const stateQuery = useQuery({ queryKey: [...lndWalletQuery.queryKey, 'state'], queryFn: () => fetchLNDWalletState() });
  const state = stateQuery.error ? undefined : stateQuery.data;
  const ready = state?.client_ready ?? false;
  const walletQuery = useQuery({ ...lndWalletQuery, enabled: ready });
  // A failed load hides the last status, so nobody acts on outdated channels.
  const wallet = ready && !walletQuery.error ? walletQuery.data : undefined;
  const walletLoading = walletQuery.isFetching;
  const [report, setReport] = useState<Report>({});
  const error = report.error ?? (walletLoading ? undefined : walletQuery.error?.message);
  // Covers the wallet state, whose key extends the wallet key.
  const refresh = () => queryClient.invalidateQueries({ queryKey: lndWalletQuery.queryKey });
  const refreshButton = (
    <button type="button" className={compactButtonCls} disabled={walletLoading} onClick={() => { setReport({}); void refresh(); }}>
      {walletLoading ? '…' : 'Refresh'}
    </button>
  );
  const [managementOpen, setManagementOpen] = useViewState('lightningManagement', true);

  return (
    <>
      <BackupSection account={account} />
      <CollapsibleSection
        title="Lightning management"
        count={wallet?.channels.length ?? 0}
        open={managementOpen}
        onToggle={() => setManagementOpen(!managementOpen)}
        actions={refreshButton}
      >
        {ready ? (
          <p className="text-[0.65rem] text-muted leading-relaxed px-1">
            Live channel and peer status from LND via taker-controller. Open or close channels below.
          </p>
        ) : null}
        {report.notice ? <div className="text-[0.65rem] text-green px-1">{report.notice}</div> : null}
        {error ? <div className="text-[0.65rem] text-red px-1">{error}</div> : null}
        {stateQuery.isFetching && !state ? <div className="text-[0.65rem] text-muted px-1">Checking wallet status…</div> : null}
        {state?.can_create ? (
          <CreateWalletForm
            account={account}
            report={setReport}
            onCreated={async () => { await Promise.all([refresh(), reload()]); }}
          />
        ) : null}
        {state?.wallet_exists && !ready ? (
          <div className="text-[0.65rem] text-red px-1 leading-relaxed">
            LND wallet is unavailable: {state.last_init_error || 'taker-controller has not completed LND initialization yet.'}
          </div>
        ) : null}
        {state && !state.lnd_reachable && !state.wallet_exists && !state.can_create ? (
          <div className="text-[0.65rem] text-muted px-1">
            LND is not reachable yet. Wait for the node to start, then refresh.
          </div>
        ) : null}
        {ready ? (
          <>
            <OpenChannelForms wallet={wallet} report={setReport} refresh={refresh} />
            {walletLoading && !wallet ? <div className="text-[0.65rem] text-muted px-1">Loading Lightning status…</div> : null}
            {wallet ? <Channels wallet={wallet} report={setReport} refresh={refresh} /> : null}
          </>
        ) : null}
      </CollapsibleSection>
      <AddressesSection account={account} wallet={wallet} loading={walletLoading} refreshButton={refreshButton} report={setReport} refresh={refresh} />
    </>
  );
}

function BackupSection({ account }: { account: TradingAccount }) {
  const { secrets } = useAccountsPanel();
  const [open, setOpen] = useViewState('lndBackup', true);
  const backup = account.lnd_channel_backup;
  const seed = account.seeds[0];
  return (
    <CollapsibleSection
      title="Backup"
      count={Number(!!account.password) + Number(!!seed) + Number(!!backup)}
      open={open}
      onToggle={() => setOpen(!open)}
    >
      <p className="text-[0.65rem] text-muted leading-relaxed px-1">
        Disaster-recovery material stored for this wallet: password, aezeed seed, and static channel backup metadata.
      </p>
      <div className="grid gap-1.5">
        <BackupField title="Wallet password">
          {account.password ? (
            <SecretRevealValue
              value={secrets.credentials[account.id]?.password}
              visible={secrets.isVisible(account.id, 'password')}
              onToggle={() => secrets.toggleCredential(account.id, 'password')}
              disabled={secrets.isRevealing(account.id)}
              revealLabel="wallet password"
            />
          ) : (
            <div className="text-[0.65rem] text-muted">Set the wallet password in Account → Edit before starting taker-controller.</div>
          )}
        </BackupField>

        <BackupField title="Aezeed seed" meta={seed ? formatDate(seed.created_at) : undefined}>
          {seed ? (
            <SecretRevealValue
              value={secrets.accounts[account.id]?.seeds.find(item => item.id === seed.id)?.seed_phrase}
              visible={secrets.isVisible(account.id, `seed:${seed.id}`)}
              onToggle={() => secrets.toggleSecret(account.id, `seed:${seed.id}`)}
              disabled={secrets.isRevealing(account.id)}
              revealLabel="aezeed seed"
            />
          ) : (
            <div className="text-[0.65rem] text-muted">
              No aezeed stored yet — set the wallet password and start taker-controller to generate one.
            </div>
          )}
        </BackupField>

        <BackupField title="Channel backup" meta={backup ? formatDate(backup.created_at) : undefined}>
          {backup ? (
            <div className="rounded border border-border bg-surface px-2 py-1.5 grid gap-1 text-xs text-muted sm:grid-cols-2">
              <div><span className="text-text">Channels:</span> {backup.channel_count}</div>
              <div><span className="text-text">Backed up:</span> {formatDate(backup.created_at)}</div>
              <div><span className="text-text">Size:</span> {formatFileSize(backup.backup_size_bytes)}</div>
              <div className="sm:col-span-2"><span className="text-text">SHA256:</span> {backup.backup_sha256}</div>
            </div>
          ) : (
            <div className="text-[0.65rem] text-muted">
              No static channel backup in the database yet — taker-controller exports after LND starts.
            </div>
          )}
        </BackupField>
      </div>
    </CollapsibleSection>
  );
}

const walletPasswordSchema = z.object({
  password: z.string().min(8),
  confirmation: z.string(),
}).refine(({ password, confirmation }) => password === confirmation);

function CreateWalletForm({ account, report, onCreated }: { account: TradingAccount; report: (report: Report) => void; onCreated: () => Promise<void> }) {
  const create = useAction();
  const { register, handleSubmit, formState: { isValid } } = useForm({
    mode: 'onChange',
    defaultValues: { password: '', confirmation: '' },
    resolver: zodResolver(walletPasswordSchema),
  });
  const submit = handleSubmit(({ password }) => perform(create, report, async () => {
    // Save the password through the unified-api accounts path, then ask
    // taker-controller to generate the wallet from it.
    await updateAccount(account.id, {
      provider: account.provider,
      email: account.email ?? '',
      password,
      phone: account.phone ?? '',
      payment_tag: account.payment_tag ?? '',
    });
    const result = await initLNDWallet();
    await onCreated();
    return result.primary_address ? `Wallet created. Primary deposit address: ${result.primary_address}` : 'Wallet created.';
  }));
  return (
    <div className="grid gap-2 rounded border border-border bg-bg px-2 py-2">
      <div className="text-xs font-semibold text-text">Create a new Lightning wallet</div>
      <p className="text-[0.65rem] text-muted leading-relaxed">
        No LND wallet exists yet. Choose a wallet password (min. 8 characters) — it
        encrypts the wallet and is required to unlock it on every restart. taker-controller
        generates a fresh 24-word seed and stores it under this account&apos;s backup.
      </p>
      <input type="password" autoComplete="new-password" className={compactInputCls} placeholder="Wallet password" {...register('password')} />
      <input type="password" autoComplete="new-password" className={compactInputCls} placeholder="Confirm password" {...register('confirmation')} />
      <div className="flex justify-end">
        <button type="button" className={compactPrimaryButtonCls} disabled={create.busy || !isValid} onClick={() => void submit()}>
          {create.busy ? 'Creating…' : 'Create wallet'}
        </button>
      </div>
    </div>
  );
}

interface ChannelFunding {
  localFundingAmountSat: string;
  pushSat: string;
  satPerVbyte: string;
  private: boolean;
}

function OpenChannelForms({ wallet, report, refresh }: { wallet: LNDWalletStatus | undefined; report: (report: Report) => void; refresh: () => Promise<void> }) {
  const presets = useQuery(lndChannelPresetsQuery).data ?? [];
  const [presetID, setPresetID] = useViewState('lndChannelPreset', '');
  const preset = presets.find(item => item.id === presetID);
  const [peer, setPeer] = useViewState('lndChannelPeer', { nodePubkey: '', peerHost: '' });
  // Both ways to open a channel share these. The fee rate starts empty, so the
  // operator has to choose one.
  const [funding, setFunding] = useViewState<ChannelFunding>('lndChannelFunding', { localFundingAmountSat: '100000', pushSat: '0', satPerVbyte: '', private: false });
  const { confirm, confirmDialog } = useConfirm();
  const open = useAction();

  const openChannel = async (mode: 'preset' | 'manual') => {
    if (!/^[1-9]\d*$/.test(funding.satPerVbyte.trim())) {
      report({ error: 'Enter a positive fee rate in whole sat/vB.' });
      return;
    }
    report({});
    const target = mode === 'preset' ? preset : undefined;
    const hasExistingChannel = !!target && [...(wallet?.channels ?? []), ...(wallet?.pending_channels ?? [])]
      .some(channel => channel.remote_pubkey.toLowerCase() === target.node_pubkey.toLowerCase());
    if (!await confirm([
      `Open ${funding.localFundingAmountSat} sats to ${target?.name ?? 'the manual peer'}?`,
      `Push amount: ${funding.pushSat || '0'} sats`,
      `Fee: ${funding.satPerVbyte} sat/vB`,
      `Visibility: ${funding.private ? 'private' : 'public'}`,
      'The channel will remain pending until its funding transaction confirms.',
      hasExistingChannel ? 'An open or pending channel already exists for this peer.' : '',
    ].filter(Boolean).join('\n'))) return;
    perform(open, report, async () => {
      const result = await openLNDChannel({
        preset_id: target?.id,
        node_pubkey: target ? undefined : peer.nodePubkey.trim(),
        peer_host: target ? undefined : peer.peerHost.trim() || undefined,
        local_funding_amount_sat: Number(funding.localFundingAmountSat),
        push_sat: Number(funding.pushSat || 0),
        sat_per_vbyte: Number(funding.satPerVbyte),
        private: funding.private,
        allow_additional_channel: hasExistingChannel,
      });
      await refresh();
      return `Channel opening submitted and is pending confirmation. Funding tx: ${result.funding_txid || 'pending'}`;
    });
  };
  const editPeer = (patch: Partial<typeof peer>) => {
    setPresetID('');
    setPeer({ ...peer, ...patch });
  };
  const fundingFields = (
    <>
      <input className={compactInputCls} value={funding.localFundingAmountSat} onChange={event => setFunding({ ...funding, localFundingAmountSat: event.target.value })} placeholder="Local funding (sats)" />
      <input className={compactInputCls} value={funding.pushSat} onChange={event => setFunding({ ...funding, pushSat: event.target.value })} placeholder="Push amount (sats)" />
      <input className={compactInputCls} value={funding.satPerVbyte} onChange={event => setFunding({ ...funding, satPerVbyte: event.target.value })} placeholder="Fee rate (whole sat/vB, required)" />
      <label className="flex items-center gap-2 text-xs text-muted">
        <input type="checkbox" checked={funding.private} onChange={event => setFunding({ ...funding, private: event.target.checked })} />
        Private channel
      </label>
    </>
  );

  return (
    <>
      <SecretItem title="Public nodes" summary="Choose a verified public peer, then confirm the channel opening">
        <div className="grid gap-1.5">
          <select className={compactInputCls} value={presetID} onChange={event => setPresetID(event.target.value)}>
            <option value="">Choose a public node…</option>
            {presets.map(item => <option key={item.id} value={item.id}>{item.name}</option>)}
          </select>
          {preset ? (
            <div className="rounded border border-border bg-bg px-2 py-1.5 grid gap-1 text-xs text-muted">
              <div><span className="text-text">Node:</span> {preset.name}</div>
              <div><span className="text-text">Pubkey:</span> {truncatePubkey(preset.node_pubkey)}</div>
              <div><span className="text-text">Host:</span> {preset.peer_host}</div>
              <div><span className="text-text">Minimum funding:</span> {formatSats(preset.min_funding_amount_sat)}</div>
              {preset.warning ? <div className="text-yellow">{preset.warning}</div> : null}
              <div>
                <a className="text-accent underline" href={preset.source_url} target="_blank" rel="noreferrer">
                  Source (verified {preset.verified_at})
                </a>
              </div>
            </div>
          ) : (
            <div className="text-[0.65rem] text-muted">Only peers with operator-published connection details are listed here.</div>
          )}
          <div className="grid gap-1.5 md:grid-cols-2">{fundingFields}</div>
          <div className="flex justify-end">
            <button
              type="button"
              className={compactPrimaryButtonCls}
              disabled={open.busy || !preset || !funding.localFundingAmountSat.trim()}
              onClick={() => void openChannel('preset')}
            >
              {open.busy ? 'Submitting…' : 'Connect and open channel'}
            </button>
          </div>
        </div>
      </SecretItem>
      <SecretItem title="Open channel" summary="Expand to connect to a hub and fund a new channel">
        <div className="grid gap-1.5 md:grid-cols-2">
          <input className={compactInputCls} value={peer.nodePubkey} onChange={event => editPeer({ nodePubkey: event.target.value })} placeholder="Hub node pubkey" />
          <input className={compactInputCls} value={peer.peerHost} onChange={event => editPeer({ peerHost: event.target.value })} placeholder="Peer host (ip:9735)" />
          {fundingFields}
        </div>
        <div className="mt-1.5 flex justify-end">
          <button
            type="button"
            className={compactPrimaryButtonCls}
            disabled={open.busy || !peer.nodePubkey.trim()}
            onClick={() => void openChannel('manual')}
          >
            {open.busy ? 'Opening…' : 'Open manual channel'}
          </button>
        </div>
      </SecretItem>
      {confirmDialog}
    </>
  );
}

function Channels({ wallet, report, refresh }: { wallet: LNDWalletStatus; report: (report: Report) => void; refresh: () => Promise<void> }) {
  const { node, channels, pending_channels: pendingChannels } = wallet;
  const { confirm, confirmDialog } = useConfirm();
  const close = useAction();
  const closeChannel = async ({ channel_point }: LNDWalletChannelSummary, force: boolean) => {
    if (!await confirm(force ? 'Force-close this channel?' : 'Cooperatively close this channel?')) return;
    perform(close, report, async () => {
      const result = await closeLNDChannel({ channel_point, force, sat_per_vbyte: 2 });
      await refresh();
      return `Channel close submitted. Closing tx: ${result.closing_txid || 'pending'}`;
    }, channel_point);
  };
  return (
    <div className="grid gap-2">
      {confirmDialog}
      <div className="rounded border border-border bg-bg px-2 py-1.5 grid gap-1 text-xs text-muted sm:grid-cols-2">
        <div><span className="text-text">Node:</span> {node.alias || truncatePubkey(node.identity_pubkey)}</div>
        <div><span className="text-text">Peers:</span> {node.num_peers}</div>
        <div><span className="text-text">Chain sync:</span> {node.synced_to_chain ? 'Synced' : 'Syncing'}</div>
        <div><span className="text-text">Graph sync:</span> {node.synced_to_graph ? 'Synced' : 'Syncing'}</div>
        <div className="sm:col-span-2"><span className="text-text">Checked:</span> {formatDate(wallet.checked_at)}</div>
      </div>
      {channels.length === 0 ? <div className="text-[0.65rem] text-muted px-1">No open Lightning channels.</div> : channels.map(channel => {
        const health = CHANNEL_HEALTH[channel.health] ?? { label: channel.health, cls: 'border-border bg-surface text-muted' };
        const closing = close.busyKey === channel.channel_point;
        return (
          <div key={channel.channel_point} className="rounded border border-border bg-surface px-2 py-1.5 grid gap-1.5">
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-xs font-semibold text-text">{channel.remote_alias || truncatePubkey(channel.remote_pubkey)}</span>
              <span className={`rounded-full border px-1.5 py-0.5 text-[0.65rem] font-medium ${health.cls}`}>{health.label}</span>
              {channel.private ? <span className="rounded-full border border-border px-1.5 py-0.5 text-[0.65rem] text-muted">Private</span> : null}
            </div>
            <div className="grid gap-1 text-xs text-muted sm:grid-cols-2">
              <div><span className="text-text">Hub pubkey:</span> {truncatePubkey(channel.remote_pubkey)}</div>
              <div><span className="text-text">Peer:</span> {channel.peer_address || '—'}</div>
              <div><span className="text-text">Capacity:</span> {formatSats(channel.capacity_sat)}</div>
              <div><span className="text-text">Local balance:</span> {formatSats(channel.local_balance_sat)}</div>
              <div><span className="text-text">Remote balance:</span> {formatSats(channel.remote_balance_sat)}</div>
              <div><span className="text-text">Active:</span> {channel.active ? 'Yes' : 'No'}</div>
            </div>
            <div className="flex flex-wrap gap-1 pt-0.5">
              <button type="button" className={compactButtonCls} disabled={closing} onClick={() => void closeChannel(channel, false)}>
                {closing ? 'Closing…' : 'Close'}
              </button>
              <button type="button" className={`${compactButtonCls} text-red`} disabled={closing} onClick={() => void closeChannel(channel, true)}>
                Force close
              </button>
            </div>
          </div>
        );
      })}
      {pendingChannels.length > 0 ? (
        <div className="grid gap-1.5">
          <div className="text-[0.65rem] font-semibold uppercase tracking-wide text-muted px-1">Pending</div>
          <div className="grid gap-1.5 sm:grid-cols-2 xl:grid-cols-3">
            {pendingChannels.map((pending, index) => (
              <div key={`${pending.remote_pubkey}-${pending.state}-${index}`} className="rounded border border-border bg-bg px-2 py-1.5 text-xs text-muted">
                <div><span className="text-text">Hub:</span> {pending.remote_alias || truncatePubkey(pending.remote_pubkey)}</div>
                <div><span className="text-text">State:</span> {pending.state}</div>
                <div><span className="text-text">Capacity:</span> {formatSats(pending.capacity_sat)}</div>
              </div>
            ))}
          </div>
        </div>
      ) : null}
    </div>
  );
}

function AddressesSection({ account, wallet, loading, refreshButton, report, refresh }: {
  account: TradingAccount;
  wallet: LNDWalletStatus | undefined;
  loading: boolean;
  refreshButton: React.ReactNode;
  report: (report: Report) => void;
  refresh: () => Promise<void>;
}) {
  const { secrets } = useAccountsPanel();
  const [open, setOpen] = useViewState('walletAddresses', true);
  const [label, setLabel] = useState('');
  const create = useAction();
  const createAddress = () => perform(create, report, async () => {
    await createLNDWalletAddress(label);
    setLabel('');
    await refresh();
    return '';
  });
  return (
    <CollapsibleSection
      title="Wallet addresses"
      count={wallet?.addresses.filter(entry => entry.kind === 'onchain').length ?? 0}
      open={open}
      onToggle={() => setOpen(!open)}
      actions={refreshButton}
    >
      <p className="text-[0.65rem] text-muted leading-relaxed px-1">
        Lightning node identity and on-chain deposit addresses from LND. Lightning payments use invoices, not static addresses.
      </p>
      <div className="grid gap-1.5 px-1 sm:grid-cols-[1fr_auto] sm:items-end">
        <input className={compactInputCls} value={label} onChange={event => setLabel(event.target.value)} placeholder="Optional label for new on-chain address" />
        <button type="button" className={compactPrimaryButtonCls} disabled={create.busy || loading} onClick={createAddress}>
          {create.busy ? 'Creating…' : 'New on-chain address'}
        </button>
      </div>
      {loading && !wallet ? <div className="text-[0.65rem] text-muted px-1">Loading addresses…</div> : null}
      {wallet ? (
        <div className="grid gap-1.5">
          {wallet.addresses.length === 0 ? <div className="text-[0.65rem] text-muted px-1">No addresses returned from LND.</div> : wallet.addresses.map(entry => {
            const field = `lnd-address:${entry.kind}:${entry.address}`;
            const visible = secrets.isVisible(account.id, field);
            return (
              <div key={`${entry.kind}-${entry.address}`} className="rounded border border-border bg-bg px-2 py-1.5 grid gap-1 text-xs text-muted">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="text-text font-medium">{entry.kind === 'lightning' ? 'Lightning node' : 'On-chain'}</span>
                  {entry.label ? <span className="rounded-full border border-border px-1.5 py-0.5 text-[0.65rem]">{visible ? entry.label : '••••••••'}</span> : null}
                  {entry.is_internal ? <span className="rounded-full border border-border px-1.5 py-0.5 text-[0.65rem]">Internal</span> : null}
                </div>
                <div className="flex items-start gap-1">
                  <pre className="min-w-0 flex-1 overflow-x-auto whitespace-pre-wrap break-all text-[0.65rem] text-text">{visible ? entry.address : '••••••••'}</pre>
                  <EyeButton visible={visible} label="wallet address" onToggle={() => secrets.toggle(account.id, field)} />
                </div>
                {entry.kind === 'onchain' ? <div><span className="text-text">Balance:</span> {formatSats(entry.balance_sat)}</div> : null}
              </div>
            );
          })}
        </div>
      ) : null}
    </CollapsibleSection>
  );
}
