import { useEffect, useEffectEvent, useState } from 'react';
import { zodResolver } from '@hookform/resolvers/zod';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { z } from '../../shared/zod';
import { useFilters } from '../../hooks/useFilters';
import { perform, type Report } from '../../shared/actionReport';
import { paymentMethodsQuery } from '../../shared/queries';
import { useAction } from '../../shared/queryClient';
import type { BisqPaymentAccountForm, PaymentMethodRow, TradingAccount } from '../../types';
import {
  createBisqPaymentAccount,
  deleteBisqPaymentAccount,
  downloadBisqAccountFile,
  fetchBisqPaymentAccountForm,
  fetchBisqPaymentAccountMappings,
  fetchBisqPaymentAccounts,
  fetchBisqPaymentMethods,
  upsertBisqPaymentAccountMapping,
} from '../../utils/api';
import { CollapsibleSection } from './AccountDetailPrimitives';
import { onDemand, PANEL_DATA_KEY, useAccountsPanel, useDraftForm, useViewState, type RevealedSecrets } from './accountsPanel';
import { compactButtonCls, compactInputCls, compactPrimaryButtonCls, formatDate, formatFileSize, truncateHash } from './accountFormat';
import { ResourceCard } from './accountUi';

type FieldValues = Record<string, string>;

function paymentMethodMatchKey(value: string) {
  return value.toLowerCase().replace(/[^a-z0-9]/g, '');
}

const ACRONYMS = new Set(['ACH', 'BLIK', 'F2F', 'IMPS', 'NEFT', 'PIX', 'SEPA', 'SWIFT', 'UPI']);

function bisqPaymentMethodLabel(id: string) {
  return id.trim().split('_').filter(Boolean).map(word => (
    ACRONYMS.has(word.toUpperCase())
      ? word.toUpperCase()
      : word.charAt(0).toUpperCase() + word.slice(1).toLowerCase()
  )).join(' ');
}

// Bisq exposes stable IDs while the local catalog uses display names, aliases, and regexes.
function catalogRowForBisqMethod(id: string, rows: PaymentMethodRow[]) {
  const key = paymentMethodMatchKey(id);
  const words = id.toLowerCase().split('_').filter(Boolean);
  const label = words.join(' ');
  const ranked = rows.map(row => {
    if ([row.name, ...row.alias_list].some(name => paymentMethodMatchKey(name) === key)) {
      return { row, score: 10_000 + row.name.length };
    }
    if (row.merge_regex) {
      try {
        if (new RegExp(row.merge_regex.replaceAll('(?i)', ''), 'i').test(label)) {
          return { row, score: 5_000 + row.name.length };
        }
      } catch {
        // The catalog editor surfaces bad regexes; exact/token matching can still succeed.
      }
    }
    const rowWords = row.name.toLowerCase().split(/[^a-z0-9]+/).filter(Boolean);
    const tokenMatch = rowWords.length > 0 && rowWords.every(word => words.includes(word));
    return { row, score: tokenMatch ? 1_000 + rowWords.length * 100 : 0 };
  });
  return ranked.sort((a, b) => b.score - a.score).find(candidate => candidate.score > 0)?.row;
}

function bisqFieldLabel(name: string) {
  if (name === 'paymentMethodId') return 'Payment method';
  if (name === 'iban') return 'IBAN';
  if (name === 'bic') return 'BIC';
  return name.replace(/([a-z0-9])([A-Z])/g, '$1 $2').replace(/^./, char => char.toUpperCase());
}

// Daemon templates contain instructional values ("your username", "primary trading …").
function blankFields(fields: FieldValues): FieldValues {
  return Object.fromEntries(Object.entries(fields).map(([name, value]) => [name, name === 'paymentMethodId' || name === 'salt' ? value : '']));
}

function findDetail(details: FieldValues, fieldName: string) {
  const wanted = paymentMethodMatchKey(fieldName);
  return Object.entries(details).find(([key]) => paymentMethodMatchKey(key) === wanted)?.[1];
}

/** The linked account's bank account in this currency, or its first one. */
function bankFor(account: TradingAccount | undefined, fiat: string) {
  return account?.bank_accounts.find(bank => !bank.currency || bank.currency.toUpperCase() === fiat) ?? account?.bank_accounts[0];
}

// The Bisq daemon may be down on its own, so this loads on the first opening and on request.
const savedAccountsQuery = {
  ...onDemand,
  queryKey: [PANEL_DATA_KEY, 'bisq-payment-accounts'],
  queryFn: async () => {
    const [saved, supported, links] = await Promise.all([
      fetchBisqPaymentAccounts(),
      fetchBisqPaymentMethods(),
      // The link badges are secondary: a failed links request yields null instead
      // of failing the whole section.
      fetchBisqPaymentAccountMappings().then(response => response.mappings, () => null),
    ]);
    return { accounts: saved.payment_accounts, supported: supported.payment_methods, links };
  },
};

type Step = 'edit' | 'review';
const draftKeyFor = (methodID: string) => `bisq-payment-account:${methodID}`;

export function BisqPaymentMethodsSection({ account }: { account: TradingAccount }) {
  const { accounts, catalog, drafts } = useAccountsPanel();
  const queryClient = useQueryClient();
  const { filters } = useFilters();
  const fiat = filters.fiat.toUpperCase();
  const [open, setOpen] = useViewState(`${account.id}:bisqPaymentMethods`, false);
  const { data, error: loadError, isFetching: loading, refetch } = useQuery({ ...savedAccountsQuery, enabled: open });
  const [report, setReport] = useState<Report>({});
  const error = report.error ?? (loading ? undefined : loadError?.message);
  const loaded = data !== undefined || loadError !== null;
  const savedAccounts = data?.accounts ?? [];
  const [methodID, setMethodID] = useViewState('bisqMethod', '');
  const [step, setStep] = useViewState<Step>('bisqMethod:step', 'edit');
  const create = useAction();
  const action = useAction();
  const catalogRow = methodID ? catalogRowForBisqMethod(methodID, catalog) : undefined;

  // Every selection starts over with a fresh form.
  const selectMethod = (next: string) => {
    setReport({});
    drafts.delete(draftKeyFor(methodID));
    setStep('edit');
    setMethodID(next);
  };
  const refresh = () => {
    setReport({});
    void refetch();
    void queryClient.invalidateQueries({ queryKey: paymentMethodsQuery.queryKey });
  };
  // Existing-account actions reload only the saved accounts, leaving a started form untouched.
  const runAction = (id: string, work: () => Promise<unknown>) => perform(action, setReport, async () => {
    await work();
    await refetch();
    return '';
  }, id);

  const methods = (data?.supported ?? [])
    .filter((method, index, all) => method.id && all.findIndex(candidate => candidate.id === method.id) === index)
    .map(({ id }) => ({ id, label: bisqPaymentMethodLabel(id), row: catalogRowForBisqMethod(id, catalog) }))
    .filter(({ row }) => {
      const linked = row?.account_id == null ? undefined : accounts.find(candidate => candidate.id === row.account_id);
      const bank = bankFor(linked, fiat);
      // A linked bank account's currency is reliable metadata. Methods without reliable
      // currency metadata remain visible rather than being guessed away.
      return !bank?.currency || bank.currency.toUpperCase() === fiat;
    })
    .sort((a, b) => a.label.localeCompare(b.label));

  return (
    <CollapsibleSection
      title="Saved payment methods"
      count={savedAccounts.length}
      open={open}
      onToggle={() => setOpen(!open)}
      actions={
        <button type="button" className={compactButtonCls} disabled={loading} onClick={refresh}>
          {loading ? 'Refreshing…' : 'Refresh'}
        </button>
      }
    >
      {error ? <div className="text-[0.65rem] text-red px-1">{error}</div> : null}
      {!loaded && loading ? <div className="text-[0.65rem] text-muted px-1">Loading…</div> : null}
      {loaded ? (
        <div className="grid gap-2 rounded-md border border-border bg-surface/40 p-2">
          <label className="grid gap-1 text-[0.65rem] text-muted">
            Bisq 1 payment method for {fiat}
            <select
              aria-label="Bisq 1 payment method"
              className={compactInputCls}
              value={methodID}
              disabled={loading || create.busy}
              onChange={event => selectMethod(event.target.value)}
            >
              <option value="">Select a payment method…</option>
              {methods.map(({ id, label, row }) => {
                let reason = '';
                if (!row) reason = ' · unavailable locally';
                else if (!row.is_active) reason = ' · inactive locally';
                else if (!row.is_linked) reason = ' · not linked locally';
                return <option key={id} value={id} disabled={reason !== ''}>{label}{reason}</option>;
              })}
            </select>
          </label>
          <div className="text-[0.6rem] text-muted">
            Methods supported by Bisq but unavailable in the local Payment Methods table stay visible in grey.
          </div>
          {methodID ? (
            <NewBisqAccount
              key={methodID}
              methodID={methodID}
              catalogRow={catalogRow}
              fiat={fiat}
              creating={create.busy}
              step={step}
              onStep={next => {
                if (next === 'review') setReport({});
                setStep(next);
              }}
              onClose={() => selectMethod('')}
              // A failure keeps the review step and the entered values for a correction.
              onCreate={fields => perform(create, setReport, async () => {
                const created = await createBisqPaymentAccount({ payment_method_id: methodID, fields });
                if (catalogRow?.name) {
                  await upsertBisqPaymentAccountMapping({
                    payment_method_name: catalogRow.name,
                    currency: fiat,
                    bisq_payment_account_id: created.id,
                    local_account_id: catalogRow.account_id ?? undefined,
                  });
                }
                await refetch();
                selectMethod('');
                return '';
              })}
            />
          ) : null}
        </div>
      ) : null}
      {savedAccounts.length > 0 ? (
        <div className="grid gap-1.5 sm:grid-cols-2">
          {savedAccounts.map(saved => {
            const busy = action.busyKey === saved.id;
            const links = data?.links?.filter(link => link.bisq_payment_account_id === saved.id);
            return (
              <ResourceCard key={saved.id} title={saved.account_name} meta={`${bisqPaymentMethodLabel(saved.payment_method_id)}${saved.trade_currency ? ` · ${saved.trade_currency}` : ''}`}>
                <div className="flex items-center justify-between gap-1.5">
                  {!links ? (
                    <span className="text-[0.65rem] text-muted">Link status unavailable</span>
                  ) : links.length > 0 ? (
                    <span className="text-[0.65rem] text-green">
                      Linked: {links.map(link => `${link.payment_method_name} ${link.currency}`).join(', ')}
                    </span>
                  ) : (
                    <span className="text-[0.65rem] text-yellow">Not linked to a payment method</span>
                  )}
                  <button
                    type="button"
                    className={compactButtonCls}
                    disabled={busy || loading || create.busy || !catalogRow?.name}
                    onClick={() => runAction(saved.id, () => upsertBisqPaymentAccountMapping({
                      payment_method_name: catalogRow!.name,
                      currency: fiat,
                      bisq_payment_account_id: saved.id,
                      local_account_id: catalogRow?.account_id ?? undefined,
                    }))}
                  >
                    Use for {fiat} trades
                  </button>
                  <button
                    type="button"
                    className={`${compactButtonCls} text-red`}
                    disabled={busy || loading || create.busy}
                    onClick={() => runAction(saved.id, () => deleteBisqPaymentAccount(saved.id))}
                  >
                    {busy ? 'Deleting…' : 'Delete'}
                  </button>
                </div>
              </ResourceCard>
            );
          })}
        </div>
      ) : null}
      {loaded && savedAccounts.length === 0 ? (
        <div className="text-[0.65rem] text-muted px-1">No payment accounts saved in Bisq 1 yet.</div>
      ) : null}
    </CollapsibleSection>
  );
}

interface NewBisqAccountProps {
  methodID: string;
  catalogRow: PaymentMethodRow | undefined;
  fiat: string;
  creating: boolean;
  step: Step;
  onStep: (step: Step) => void;
  onClose: () => void;
  onCreate: (fields: FieldValues) => void;
}

function NewBisqAccount(props: NewBisqAccountProps) {
  const { data: template, error } = useQuery({
    queryKey: ['bisq-payment-account-form', props.methodID],
    queryFn: () => fetchBisqPaymentAccountForm(props.methodID),
    staleTime: Infinity,
  });
  if (error) return <div className="text-[0.65rem] text-red px-1">{error.message}</div>;
  if (!template) return <div className="text-[0.65rem] text-muted">Loading account form…</div>;
  if (!template.supported) {
    return (
      <div className="text-[0.65rem] text-yellow">
        This Bisq form cannot be rendered safely: {template.unsupported_reason || 'unsupported form shape'}
      </div>
    );
  }
  return <NewBisqAccountForm {...props} template={template} />;
}

const bisqAccountSchema = z.record(z.string(), z.string())
  .refine(fields => !!fields.accountName?.trim(), { path: ['accountName'] });

/**
 * What the linked local account knows about a Bisq account's fields. The revealed
 * values go straight into the form, never into the query cache, and a failed
 * reveal leaves its fields empty.
 */
async function linkedValues(account: TradingAccount, methodID: string, fields: string[], fiat: string, secrets: RevealedSecrets): Promise<FieldValues> {
  const maskedBank = bankFor(account, fiat);
  const [bank, credentials] = await Promise.all([
    maskedBank && secrets.revealAccount(account.id).then(revealed => revealed.bank_accounts.find(({ id }) => id === maskedBank.id) ?? maskedBank, () => maskedBank),
    secrets.revealCredentials(account.id).catch(() => undefined),
  ]);
  const label = bisqPaymentMethodLabel(methodID);
  type Candidate = [field: string, value: string | null | undefined];
  // Later entries win.
  const candidates: Candidate[] = [
    ...(bank ? [
      ...fields.map((field): Candidate => [field, findDetail(bank.details, field)]),
      ['accountName', `${label} ${bank.label || bank.owner_name}`],
      ['holderName', bank.owner_name],
      ['bankAccountName', bank.owner_name],
      ['contact', bank.owner_name],
      ['iban', bank.details.iban],
      ['bic', bank.details.bic],
      ['country', bank.country],
      ['tradeCurrencies', bank.currency],
      ['selectedTradeCurrency', bank.currency],
    ] satisfies Candidate[] : []),
    ...(credentials ? [
      ['accountName', `${label} ${account.provider}`],
      ['email', credentials.email],
      ['userName', credentials.payment_tag || credentials.email],
      ['holderName', credentials.payment_tag],
      ['phone', credentials.phone],
      ['mobileNr', credentials.phone],
      ['accountId', credentials.payment_tag],
      ['accountNr', credentials.payment_tag],
      ['cashTag', credentials.payment_tag],
    ] satisfies Candidate[] : []),
  ];
  return Object.fromEntries(candidates.flatMap(([field, value]) => (value?.trim() ? [[field, value.trim()]] : [])));
}

function NewBisqAccountForm({ methodID, catalogRow, fiat, creating, step, onStep, onClose, onCreate, template }: NewBisqAccountProps & { template: BisqPaymentAccountForm }) {
  const { accounts, drafts, secrets } = useAccountsPanel();
  const draftKey = draftKeyFor(methodID);
  const initial = blankFields(template.fields);
  const linkedAccount = catalogRow?.account_id == null ? undefined : accounts.find(candidate => candidate.id === catalogRow.account_id);
  const [prefilling, setPrefilling] = useState(() => linkedAccount !== undefined && !drafts.has(draftKey));
  const form = useDraftForm<FieldValues>(draftKey, {
    defaultValues: initial,
    resolver: zodResolver(bisqAccountSchema),
  });

  // Read on every render: the form tracks this only after it was read.
  const { isValid } = form.formState;

  const loadLinkedValues = useEffectEvent(() => (prefilling && linkedAccount ? linkedValues(linkedAccount, methodID, Object.keys(initial), fiat, secrets) : null));
  const prefill = useEffectEvent((values: FieldValues) => {
    for (const [field, value] of Object.entries(values)) {
      // What the operator typed in the meantime stays.
      if (field in initial && form.getValues(field) === initial[field]) form.setValue(field, value);
    }
    void form.trigger();
    setPrefilling(false);
  });
  useEffect(() => {
    let current = true;
    void loadLinkedValues()?.then(values => { if (current) prefill(values); });
    return () => { current = false; };
  }, []);

  if (step === 'review') {
    return (
      <div className="grid gap-2 rounded border border-border bg-surface p-2">
        <div className="text-[0.68rem] font-semibold text-text">Review before creating in Bisq</div>
        <dl className="grid gap-1 text-[0.65rem] sm:grid-cols-2">
          {Object.entries(form.getValues()).map(([field, value]) => (
            <div key={field} className="min-w-0">
              <dt className="text-muted">{bisqFieldLabel(field)}</dt>
              <dd className="break-all text-text">{field === 'salt' && !value ? 'Generated by Bisq' : value || '—'}</dd>
            </div>
          ))}
        </dl>
        <div className="text-[0.6rem] text-yellow">
          Nothing has been created yet. The next button is the only action that writes to the Bisq daemon.
        </div>
        <div className="flex flex-wrap justify-end gap-1.5">
          <button type="button" className={compactButtonCls} disabled={creating} onClick={() => onStep('edit')}>
            Back to edit
          </button>
          <button type="button" className={compactPrimaryButtonCls} disabled={creating} onClick={() => onCreate(form.getValues())}>
            {creating ? 'Creating…' : 'Create and link payment account'}
          </button>
        </div>
      </div>
    );
  }
  return (
    <>
      {prefilling ? <div className="text-[0.65rem] text-muted">Loading account form…</div> : null}
      <div className="grid gap-2">
        {catalogRow ? (
          <div className="text-[0.6rem] text-muted">
            Local source: {catalogRow.name}{catalogRow.link_label ? ` · ${catalogRow.link_label}` : ''}. Prefilled values remain editable.
          </div>
        ) : null}
        <div className="grid gap-1.5 sm:grid-cols-2">
          {Object.entries(template.fields).map(([field, hint]) => (
            <label key={field} className="grid gap-1 text-[0.65rem] text-muted">
              {bisqFieldLabel(field)}
              <input
                className={compactInputCls}
                readOnly={field === 'paymentMethodId'}
                placeholder={field === 'salt' ? 'Optional account-age salt (hex)' : hint}
                {...form.register(field)}
              />
            </label>
          ))}
        </div>
        <div className="flex justify-end gap-1.5">
          <button type="button" className={compactButtonCls} onClick={onClose}>Cancel</button>
          <button type="button" className={compactPrimaryButtonCls} disabled={prefilling || !isValid} onClick={() => onStep('review')}>
            Review payment account
          </button>
        </div>
      </div>
    </>
  );
}

export function BisqAccountFileSection({ account }: { account: TradingAccount }) {
  const backup = account.account_file_backup;
  const [report, setReport] = useState<Report>({});
  const download = useAction();
  const saveFile = () => perform(download, setReport, async () => {
    const url = URL.createObjectURL(await downloadBisqAccountFile(account.id));
    const link = document.createElement('a');
    link.href = url;
    link.download = backup?.file_name || 'UserPayload';
    link.click();
    URL.revokeObjectURL(url);
    return '';
  });
  return (
    <div className="grid gap-1.5 pb-1.5 border-b border-border">
      <div className="grid gap-0.5">
        <span className="text-xs font-semibold text-text">Account file</span>
        <p className="text-[0.65rem] text-muted leading-relaxed">
          Latest backup stored in the database (not the live file in the Bisq container).
        </p>
      </div>
      {backup ? (
        <>
          <div className="grid gap-1 text-xs text-muted sm:grid-cols-2">
            <div><span className="text-text">File:</span> {backup.file_name}</div>
            <div><span className="text-text">Size:</span> {formatFileSize(backup.file_size_bytes)}</div>
            <div><span className="text-text">Modified:</span> {formatDate(backup.modified_at ?? backup.created_at)}</div>
            <div><span className="text-text">SHA256:</span> {truncateHash(backup.file_sha256)}</div>
          </div>
          <div className="flex items-center gap-2">
            <button type="button" className={compactButtonCls} disabled={download.busy} onClick={saveFile}>
              {download.busy ? 'Preparing…' : 'Download account file'}
            </button>
            {report.error ? <span className="text-[0.65rem] text-red">{report.error}</span> : null}
          </div>
        </>
      ) : (
        <div className="text-[0.65rem] text-muted px-1">No account file backed up yet.</div>
      )}
      <a className={`${compactButtonCls} w-fit`} href={`/api/trading/accounts/${account.id}/bisq-data-directory`}>
        Download complete Bisq data directory
      </a>
      <p className="text-[0.65rem] text-muted leading-relaxed">
        Contains the full <span className="font-mono">Bisq/</span> directory for local Bisq 1 recovery. Close the local GUI before replacing its data directory.
      </p>
    </div>
  );
}
