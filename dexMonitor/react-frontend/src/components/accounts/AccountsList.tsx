import type { DragEvent } from 'react';
import type { TradingAccount } from '../../types';
import { useAccountsPanel } from './accountsPanel';
import { summarizeAccount, serviceOf } from './accountSummary';
import { HealthBadge } from './accountUi';

export type AccountGroup = { category: string; accounts: TradingAccount[] };

export function AccountsList({ groups, selectedID, onSelect, onReorder }: {
  groups: AccountGroup[];
  selectedID: number | undefined;
  onSelect: (accountID: number) => void;
  /** Given for the payment accounts only: they form one list in priority order. */
  onReorder?: (fromID: number, toID: number) => void;
}) {
  return (
    <div data-testid="accounts-list" className="grid content-start gap-3">
      {groups.map(group => (
        <section key={group.category} className="grid gap-2">
          {!onReorder ? (
            <div className="flex items-center justify-between gap-2">
              <div className="text-[0.6rem] font-semibold uppercase tracking-[0.18em] text-muted">{group.category}</div>
              <div className="h-px flex-1 bg-border" />
            </div>
          ) : null}
          <div className="grid gap-2">
            {group.accounts.map(account => (
              <AccountCard key={account.id} account={account} selected={selectedID === account.id} onSelect={() => onSelect(account.id)} onReorder={onReorder} />
            ))}
          </div>
        </section>
      ))}
    </div>
  );
}

function AccountCard({ account, selected, onSelect, onReorder }: {
  account: TradingAccount;
  selected: boolean;
  onSelect: () => void;
  onReorder?: (fromID: number, toID: number) => void;
}) {
  const { catalog, serviceVersions } = useAccountsPanel();
  const { name, category, badges, linked, isPayment, active } = summarizeAccount(account, catalog);
  const version = serviceOf(account, serviceVersions)?.version;
  // Unlinked payment accounts cannot be active; show Unlinked where the priority pill sits.
  const unlinked = isPayment && !linked;
  const priority = onReorder && !unlinked ? account.payment_priority : 0;
  const canReorder = priority > 0;
  const drop = (event: DragEvent) => {
    event.preventDefault();
    const fromID = Number(event.dataTransfer.getData('text/plain'));
    if (Number.isInteger(fromID) && fromID !== account.id) onReorder?.(fromID, account.id);
  };

  return (
    <button
      type="button"
      data-testid={`account-summary-card-${account.id}`}
      draggable={canReorder}
      title={canReorder ? 'Drag to reorder payment account' : undefined}
      className={`w-full rounded-lg border p-3 text-left transition ${
        !active
          ? selected
            ? 'border-border bg-surface text-muted shadow-sm'
            : 'border-border/70 bg-surface/50 text-muted hover:border-border hover:bg-surface/70'
          : selected
            ? 'border-accent bg-accent/5 shadow-sm'
            : 'border-border bg-bg hover:border-accent/40 hover:bg-surface'
      }`}
      onClick={onSelect}
      onDragStart={onReorder && (event => {
        event.dataTransfer.effectAllowed = 'move';
        event.dataTransfer.setData('text/plain', String(account.id));
      })}
      onDragOver={canReorder ? event => event.preventDefault() : undefined}
      onDrop={onReorder && drop}
    >
      <div className="flex items-start justify-between gap-3">
        <div className="min-w-0">
          <div className={`truncate text-sm font-semibold ${active ? 'text-text' : 'text-muted'}`}>{name}</div>
          <div className="mt-1 text-[0.68rem] text-muted">{category}</div>
          {selected && version ? <div className="mt-1 truncate font-mono text-[0.65rem] text-muted">{version}</div> : null}
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          {unlinked ? (
            <span className="rounded-full border border-red/40 bg-red/10 px-1.5 py-0.5 text-[0.65rem] font-semibold text-red">
              Unlinked
            </span>
          ) : canReorder ? (
            <span className="rounded-full border border-accent/40 bg-accent/10 px-1.5 py-0.5 text-[0.65rem] font-semibold text-accent" aria-label={`Priority ${priority}`}>
              {priority}
            </span>
          ) : null}
          {!isPayment ? <HealthBadge account={account} compact /> : null}
        </div>
      </div>
      <div className="mt-2 flex flex-wrap gap-1">
        <span
          className={`rounded-full border px-1.5 py-0.5 text-[0.65rem] font-medium ${
            active ? 'border-green/40 bg-green/10 text-green' : 'border-border bg-surface text-muted'
          }`}
        >
          {active ? 'Active' : 'Inactive'}
        </span>
        {linked ? (
          <span className="rounded-full border border-green/40 bg-green/10 px-1.5 py-0.5 text-[0.65rem] font-medium text-green">
            Linked
          </span>
        ) : null}
        {badges.map(badge => (
          <span key={badge} className="rounded-full border border-border px-1.5 py-0.5 text-[0.65rem] text-muted">
            {badge}
          </span>
        ))}
      </div>
    </button>
  );
}
