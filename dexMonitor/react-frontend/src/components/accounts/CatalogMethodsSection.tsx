import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { perform, type Report } from '../../shared/actionReport';
import { paymentMethodsQuery } from '../../shared/queries';
import { useAction } from '../../shared/queryClient';
import type { PaymentMethodRow, TradingAccount } from '../../types';
import { fetchDexConnections, updatePaymentMethod } from '../../utils/api';
import { CollapsibleSection } from './AccountDetailPrimitives';
import { setAccountActive, useAccountsPanel, useSave, useViewState } from './accountsPanel';
import { compactButtonCls, compactPrimaryButtonCls } from './accountFormat';
import { DexConnectionsPanel } from './DexConnectionsPanel';
import { connectionCounts } from './dexConnectionCounts';

/** The payment methods of the account's category, and which of them are linked to it. */
export function CatalogMethodsSection({ account }: { account: TradingAccount }) {
  const { catalog } = useAccountsPanel();
  const [open, setOpen] = useViewState(`${account.id}:catalogMethods`, true);
  const methods = catalog.filter(row => row.category === account.category).sort((a, b) => a.name.localeCompare(b.name));
  return (
    <CollapsibleSection
      title="Catalog methods"
      count={methods.filter(row => row.account_id === account.id).length}
      open={open}
      onToggle={() => setOpen(!open)}
    >
      {methods.length > 0
        ? <CatalogMethodLinks account={account} methods={methods} />
        : <p className="text-[0.65rem] text-muted px-1">No {account.category} catalog methods yet.</p>}
    </CollapsibleSection>
  );
}

function CatalogMethodLinks({ account, methods }: { account: TradingAccount; methods: PaymentMethodRow[] }) {
  const queryClient = useQueryClient();
  const { save } = useSave(account.id);
  const link = useAction();
  const [report, setReport] = useState<Report>({});
  const [openID, setOpenID] = useState<number | null>(null);
  const connections = useQuery({
    queryKey: ['dex-connections'],
    queryFn: () => fetchDexConnections(),
    enabled: openID !== null,
  });
  const toggleConnections = (id: number) => {
    setOpenID(openID === id ? null : id);
    if (openID !== id) void connections.refetch();
  };
  const setLink = (row: PaymentMethodRow, accountID: number | null) => perform(link, setReport, async () => {
    const { payment_methods: rows } = await updatePaymentMethod(row.id, {
      merge_regex: row.merge_regex,
      alias_list: row.alias_list ?? [],
      sources: row.sources ?? [],
      currencies: row.currencies ?? [],
      category: row.category,
      account_id: accountID,
      priority: row.priority,
    });
    queryClient.setQueryData(paymentMethodsQuery.queryKey, rows);
    // An account without a linked method must not stay active.
    if (account.is_active && !rows.some(candidate => candidate.account_id === account.id)) {
      save(() => setAccountActive(account, false));
    }
    return '';
  }, String(row.id));

  return (
    <div className="grid gap-1.5 px-1">
      <p className="text-[0.65rem] text-muted leading-relaxed">
        Only catalog methods in the {account.category} category are listed. Each method can be linked to one payment account.
      </p>
      <div className="grid gap-1">
        {methods.map(row => {
          const linkedHere = row.account_id === account.id;
          const linkedElsewhere = row.account_id != null && !linkedHere;
          const busy = link.busyKey === String(row.id);
          const connectionsOpen = openID === row.id;
          const methodConnections = connections.data?.methods.find(method => method.payment_method_id === row.id);
          const counts = connectionCounts(methodConnections);
          return (
            <div key={row.id} className="grid gap-1">
              <div className={`flex items-center gap-2 text-xs ${linkedElsewhere ? 'text-muted' : 'text-text'}`}>
                <span className="min-w-0 flex-1 truncate">{row.name}</span>
                {linkedElsewhere ? (
                  <span className="shrink-0 text-[0.62rem] text-muted">linked elsewhere</span>
                ) : linkedHere ? (
                  <>
                    <span className={`shrink-0 text-[0.62rem] ${row.is_active ? 'text-green' : 'text-muted'}`}>linked</span>
                    <button
                      type="button"
                      className={connectionsOpen ? compactPrimaryButtonCls : compactButtonCls}
                      aria-expanded={connectionsOpen}
                      onClick={() => toggleConnections(row.id)}
                      title="Show which DEXes can pay into this method"
                    >
                      DEX connections{methodConnections ? ` · ${counts.connected}/${counts.total}` : ''}
                      {counts.problems > 0 ? <span className="ml-1 text-red">!</span> : null}
                    </button>
                    <button type="button" className={compactButtonCls} disabled={link.busy} onClick={() => setLink(row, null)}>
                      {busy ? '…' : 'Unlink'}
                    </button>
                  </>
                ) : (
                  <button type="button" className={compactPrimaryButtonCls} disabled={link.busy} onClick={() => setLink(row, account.id)}>
                    {busy ? '…' : 'Link'}
                  </button>
                )}
              </div>
              {connectionsOpen && linkedHere ? (
                methodConnections ? (
                  <DexConnectionsPanel
                    method={methodConnections}
                    venueErrors={connections.data?.errors ?? {}}
                    onChanged={async () => { await connections.refetch(); }}
                  />
                ) : connections.isFetching ? (
                  <p className="text-[0.65rem] text-muted">Checking DEX connections…</p>
                ) : connections.error ? (
                  <p className="text-[0.65rem] text-red">{connections.error.message}</p>
                ) : (
                  <p className="text-[0.65rem] text-muted">
                    {row.is_active ? 'This method is not linked to an active account yet.' : 'Activate this method to connect it to DEXes.'}
                  </p>
                )
              ) : null}
            </div>
          );
        })}
      </div>
      {report.error ? <p className="text-[0.65rem] text-red">{report.error}</p> : null}
    </div>
  );
}
