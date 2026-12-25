import { useState } from 'react';
import type { DexConnectionMethod, DexVenueConnection } from '../../api/takerControllerContract';
import {
  createHodlHodlInstruction,
  updatePaymentMethodChatTemplate,
  upsertBisqPaymentAccountMapping,
  upsertHodlHodlInstructionMapping,
} from '../../utils/api';

const inputCls =
  'w-full rounded-md border border-border bg-bg px-2 py-1.5 text-xs text-text outline-none focus:border-accent';
const buttonCls =
  'rounded-md border border-border bg-bg px-2 py-1 text-xs font-medium text-text transition hover:bg-surface disabled:opacity-50';
const primaryButtonCls =
  'rounded-md border border-accent bg-accent/10 px-2 py-1 text-xs font-medium text-accent transition hover:bg-accent/20 disabled:opacity-50';

type Status = DexVenueConnection['status'];

const STATUS_STYLE: Record<Status, { label: string; cls: string }> = {
  connected: { label: 'Connected', cls: 'text-green border-green/40 bg-green/10' },
  missing: { label: 'Not connected', cls: 'text-muted border-border bg-bg' },
  broken: { label: 'Broken link', cls: 'text-red border-red/40 bg-red/10' },
  needs_setup: { label: 'Needs setup', cls: 'text-yellow border-yellow/40 bg-yellow/10' },
  unavailable: { label: "Can't verify", cls: 'text-yellow border-yellow/40 bg-yellow/10' },
  unsupported: { label: 'Monitoring only', cls: 'text-muted border-border bg-bg' },
};

export function StatusChip({ status }: { status: Status }) {
  const style = STATUS_STYLE[status] ?? STATUS_STYLE.missing;
  return (
    <span className={`shrink-0 rounded border px-1.5 py-0.5 text-[0.6rem] font-medium ${style.cls}`}>
      {style.label}
    </span>
  );
}

interface PanelProps {
  method: DexConnectionMethod;
  venueErrors: Record<string, string>;
  onChanged: () => Promise<void> | void;
}

/**
 * DexConnectionsPanel lists, for one linked payment method, every DEX and
 * whether it knows which of our payout details to give the buyer, with the
 * action that connects it in place.
 */
export function DexConnectionsPanel({ method, venueErrors, onChanged }: PanelProps) {
  return (
    <div className="grid gap-1.5 rounded border border-border bg-surface p-2" data-testid={`dex-connections-${method.name}`}>
      {method.venues.map(venue => (
        <VenueRow key={venue.dex} method={method} venue={venue} venueError={venueErrors[venue.dex]} onChanged={onChanged} />
      ))}
    </div>
  );
}

function VenueRow({
  method,
  venue,
  venueError,
  onChanged,
}: {
  method: DexConnectionMethod;
  venue: DexVenueConnection;
  venueError?: string;
  onChanged: PanelProps['onChanged'];
}) {
  const [open, setOpen] = useState(false);
  const canEdit = venue.status !== 'unsupported' && Boolean(venue.bisq || venue.chat || venue.hodlhodl);
  return (
    <div className="grid gap-1 border-b border-border/60 pb-1.5 last:border-b-0 last:pb-0">
      <div className="flex items-start gap-2 text-xs">
        <span className="w-16 shrink-0 font-medium text-text">{venue.label}</span>
        <StatusChip status={venue.status} />
        <span className="min-w-0 flex-1 text-[0.65rem] leading-snug text-muted">
          {venue.summary}
          {!venue.offered && venue.status !== 'unsupported' ? (
            <span className="block text-[0.6rem] italic">No {venue.label} offer has listed {method.name} yet.</span>
          ) : null}
        </span>
        {canEdit ? (
          <button type="button" className={buttonCls} onClick={() => setOpen(value => !value)} aria-expanded={open}>
            {open ? 'Close' : venue.status === 'connected' ? 'Change' : 'Connect'}
          </button>
        ) : null}
      </div>
      {open && canEdit ? (
        <div className="ml-16 grid gap-1.5 pl-2">
          {venue.bisq ? <BisqEditor method={method} venue={venue} onChanged={onChanged} /> : null}
          {venue.chat ? <ChatEditor method={method} venue={venue} onChanged={onChanged} /> : null}
          {venue.hodlhodl ? <HodlHodlEditor method={method} venue={venue} venueError={venueError} onChanged={onChanged} /> : null}
        </div>
      ) : null}
    </div>
  );
}

function useAction(onChanged: PanelProps['onChanged']) {
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const run = async (key: string, action: () => Promise<unknown>) => {
    setBusy(key);
    setError(null);
    try {
      await action();
      await onChanged();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Saving failed');
    } finally {
      setBusy(null);
    }
  };
  return { busy, error, run };
}

function BisqEditor({ method, venue, onChanged }: { method: DexConnectionMethod; venue: DexVenueConnection; onChanged: PanelProps['onChanged'] }) {
  const { busy, error, run } = useAction(onChanged);
  const links = venue.bisq?.links ?? [];
  const candidates = venue.bisq?.candidates ?? [];
  return (
    <div className="grid gap-1 text-[0.65rem]">
      {links.map(link => (
        <div key={link.currency} className={link.valid ? 'text-text' : 'text-red'}>
          {link.currency}: {link.valid ? link.bisq_account_name : link.problem}
        </div>
      ))}
      {candidates.length === 0 ? (
        <p className="text-muted">
          The Bisq daemon has no {method.name} payment account. Create one in this account's Bisq section; it is linked here
          automatically.
        </p>
      ) : (
        candidates.map(candidate => {
          const currency = candidate.trade_currency.toUpperCase();
          const linkedHere = links.some(link => link.valid && link.currency === currency && link.bisq_payment_account_id === candidate.id);
          return (
            <div key={candidate.id} className="flex items-center gap-2">
              <span className="min-w-0 flex-1 truncate text-text">
                {candidate.account_name} <span className="text-muted">· {candidate.payment_method_id} · {currency || '—'}</span>
              </span>
              {linkedHere ? (
                <span className="text-green">used for {currency}</span>
              ) : (
                <button
                  type="button"
                  className={primaryButtonCls}
                  disabled={busy !== null || !currency}
                  onClick={() =>
                    void run(candidate.id, () =>
                      upsertBisqPaymentAccountMapping({
                        payment_method_name: method.name,
                        currency,
                        bisq_payment_account_id: candidate.id,
                        local_account_id: method.account_id,
                      }),
                    )
                  }
                >
                  {busy === candidate.id ? 'Linking…' : `Use for ${currency} trades`}
                </button>
              )}
            </div>
          );
        })
      )}
      {error ? <p className="text-red">{error}</p> : null}
    </div>
  );
}

function ChatEditor({ method, venue, onChanged }: { method: DexConnectionMethod; venue: DexVenueConnection; onChanged: PanelProps['onChanged'] }) {
  const { busy, error, run } = useAction(onChanged);
  const [draft, setDraft] = useState(venue.chat?.template ?? '');
  const unchanged = draft.trim() === (venue.chat?.template ?? '').trim();
  return (
    <div className="grid gap-1 text-[0.65rem]">
      <p className="text-muted">
        Sent to the buyer in the {venue.label} trade chat. Put the {method.name} details the buyer should pay to; they must match
        the account the fiat controller watches.
      </p>
      <textarea
        className={`${inputCls} min-h-16`}
        value={draft}
        onChange={event => setDraft(event.target.value)}
        aria-label={`${venue.label} chat message for ${method.name}`}
      />
      <div className="flex justify-end">
        <button
          type="button"
          className={primaryButtonCls}
          disabled={busy !== null || unchanged || draft.trim() === ''}
          onClick={() =>
            void run('save', () =>
              updatePaymentMethodChatTemplate(method.payment_method_id, venue.dex, {
                template: draft,
                is_active: true,
                trade_direction: 'bid',
              }),
            )
          }
        >
          {busy ? 'Saving…' : 'Save message'}
        </button>
      </div>
      {error ? <p className="text-red">{error}</p> : null}
    </div>
  );
}

function HodlHodlEditor({
  method,
  venue,
  venueError,
  onChanged,
}: {
  method: DexConnectionMethod;
  venue: DexVenueConnection;
  venueError?: string;
  onChanged: PanelProps['onChanged'];
}) {
  const { busy, error, run } = useAction(onChanged);
  const candidates = (venue.hodlhodl?.candidates ?? []).filter(candidate => candidate.matches);
  const options = venue.hodlhodl?.method_options ?? [];
  const linkedID = venue.hodlhodl?.link?.instruction_id ?? '';
  const [selected, setSelected] = useState(linkedID || candidates[0]?.id || '');
  const [creating, setCreating] = useState(candidates.length === 0);
  const [optionID, setOptionID] = useState(options[0]?.id ?? '');
  const [name, setName] = useState(`${method.name} payouts`.slice(0, 40));
  const [details, setDetails] = useState('');
  if (venue.status === 'needs_setup' || (venueError && !venue.hodlhodl?.link && candidates.length === 0 && options.length === 0)) {
    return <p className="text-[0.65rem] text-muted">{venueError ?? venue.summary}</p>;
  }
  return (
    <div className="grid gap-1.5 text-[0.65rem]">
      <p className="text-muted">The buyer is told to pay into the instruction selected here.</p>
      {candidates.length > 0 ? (
        <div className="flex items-center gap-2">
          <select
            className={inputCls}
            value={selected}
            onChange={event => setSelected(event.target.value)}
            aria-label={`HodlHodl payment instruction for ${method.name}`}
          >
            {candidates.map(candidate => (
              <option key={candidate.id} value={candidate.id}>
                {candidate.name || '(unnamed)'} · {candidate.payment_method_name}
              </option>
            ))}
          </select>
          <button
            type="button"
            className={primaryButtonCls}
            disabled={busy !== null || !selected || selected === linkedID}
            onClick={() =>
              void run('save', () =>
                upsertHodlHodlInstructionMapping({ payment_method_name: method.name, hodlhodl_instruction_id: selected }),
              )
            }
          >
            {busy === 'save' ? 'Saving…' : 'Use this instruction'}
          </button>
        </div>
      ) : (
        <p className="text-muted">Your HodlHodl account has no saved payment instruction for {method.name} yet.</p>
      )}
      {options.length === 0 ? (
        <p className="text-muted">HodlHodl lists no payment method matching {method.name}, so no instruction can be created for it.</p>
      ) : creating ? (
        <div className="grid gap-1 rounded border border-border p-1.5">
          <div className="font-medium text-text">New instruction on HodlHodl</div>
          {options.length > 1 ? (
            <select
              className={inputCls}
              value={optionID}
              onChange={event => setOptionID(event.target.value)}
              aria-label={`HodlHodl payment method for ${method.name}`}
            >
              {options.map(option => (
                <option key={option.id} value={option.id}>
                  {option.name} · {option.type}
                </option>
              ))}
            </select>
          ) : (
            <span className="text-muted">
              HodlHodl method: {options[0].name} · {options[0].type}
            </span>
          )}
          <input
            className={inputCls}
            value={name}
            maxLength={40}
            onChange={event => setName(event.target.value)}
            aria-label="Instruction name (only visible to you)"
            placeholder="Name (only visible to you)"
          />
          <textarea
            className={`${inputCls} min-h-16`}
            value={details}
            onChange={event => setDetails(event.target.value)}
            aria-label="Payment details shown to the buyer"
            placeholder={`The ${method.name} details the buyer pays to`}
          />
          <p className="text-muted">These must be the details of the account the fiat controller watches for {method.name}.</p>
          <div className="flex justify-end gap-1">
            {candidates.length > 0 ? (
              <button type="button" className={buttonCls} onClick={() => setCreating(false)}>
                Cancel
              </button>
            ) : null}
            <button
              type="button"
              className={primaryButtonCls}
              disabled={busy !== null || !optionID || !name.trim() || !details.trim()}
              onClick={() =>
                void run('create', () =>
                  createHodlHodlInstruction({
                    payment_method_name: method.name,
                    hodlhodl_payment_method_id: optionID,
                    name: name.trim(),
                    details: details.trim(),
                  }),
                )
              }
            >
              {busy === 'create' ? 'Creating…' : 'Create on HodlHodl and use it'}
            </button>
          </div>
        </div>
      ) : (
        <div className="flex justify-end">
          <button type="button" className={buttonCls} onClick={() => setCreating(true)}>
            New instruction…
          </button>
        </div>
      )}
      {error ? <p className="text-red">{error}</p> : null}
    </div>
  );
}
