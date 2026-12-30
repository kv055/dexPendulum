import { useRef, useState } from 'react';
import * as Tabs from '@radix-ui/react-tabs';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { chatExchangeForProvider, chatExchangeLabel, type ChatExchange } from '../../features/trading/providerRegistry';
import { perform, type Report } from '../../shared/actionReport';
import { paymentMethodsQuery } from '../../shared/queries';
import { useAction } from '../../shared/queryClient';
import type { PaymentMethodChatTemplate, PaymentMethodRow, TradingAccount } from '../../types';
import { deletePaymentMethodChatTemplate, fetchPaymentMethodChatTemplates, updatePaymentMethodChatTemplate } from '../../utils/api';
import { CollapsibleSection } from './AccountDetailPrimitives';
import { onDemand, PANEL_DATA_KEY, useAccountsPanel, useViewState } from './accountsPanel';
import { compactButtonCls, compactInputCls, compactPrimaryButtonCls } from './accountFormat';
import { EyeButton } from './accountUi';

const TEMPLATES_KEY = [PANEL_DATA_KEY, 'chat-templates'];
type TemplatesByMethod = Record<number, PaymentMethodChatTemplate[]>;

const DIRECTIONS = ['bid', 'ask'] as const;
type Direction = typeof DIRECTIONS[number];

type Draft = { template: string; is_active: boolean };
/** Unsaved templates by `${method id}:${direction}`. */
type Drafts = Record<string, Draft | undefined>;

const isTemplateFor = (exchange: ChatExchange, direction: Direction) => (template: PaymentMethodChatTemplate) =>
  template.exchange === exchange && (template.trade_direction ?? 'bid') === direction;

export function ChatTemplatesSection({ account }: { account: TradingAccount }) {
  const exchange = chatExchangeForProvider(account.provider);
  return exchange ? <ChatTemplates account={account} exchange={exchange} /> : null;
}

function ChatTemplates({ account, exchange }: { account: TradingAccount; exchange: ChatExchange }) {
  const { catalog } = useAccountsPanel();
  const queryClient = useQueryClient();
  const [open, setOpen] = useViewState(`${account.id}:chatPaymentMethods`, false);
  const [expandedID, setExpandedID] = useViewState<number | null>(`${account.id}:chatPaymentMethods:expanded`, null);
  const [drafts, setDrafts] = useViewState<Drafts>(`${account.id}:chatPaymentMethods:drafts`, {});
  const [report, setReport] = useState<Report>({});
  const { data: templates, error: loadError, isFetching: loading, refetch } = useQuery({
    ...onDemand,
    queryKey: TEMPLATES_KEY,
    queryFn: async (): Promise<TemplatesByMethod> => {
      const methods = await queryClient.fetchQuery(paymentMethodsQuery);
      return Object.fromEntries(await Promise.all(methods.map(async ({ id }) =>
        [id, (await fetchPaymentMethodChatTemplates(id)).chat_templates] as const,
      )));
    },
    enabled: open,
  });
  const error = report.error ?? (loading ? undefined : loadError?.message);
  const methods = catalog.filter(method => method.is_active || templates?.[method.id]?.some(template => template.exchange === exchange));
  const reload = () => {
    setReport({});
    setDrafts({});
    void refetch();
  };

  return (
    <CollapsibleSection
      title="Chat payment methods"
      count={methods.length}
      open={open}
      onToggle={() => {
        setOpen(!open);
        if (!open) reload();
      }}
      actions={
        <button type="button" className={compactButtonCls} disabled={loading} onClick={reload}>
          {loading ? 'Refreshing…' : 'Refresh'}
        </button>
      }
    >
      <div className="grid gap-2">
        <p className="text-[0.65rem] text-muted">
          Add a message template for each payment method you use on {chatExchangeLabel(exchange)}. These chat-only venues do not create a separate DEX payment account.
        </p>
        {error ? <p className="text-[0.65rem] text-red">{error}</p> : null}
        {loading ? <p className="text-[0.65rem] text-muted">Loading payment methods…</p> : null}
        {!loading && methods.length === 0 ? (
          <p className="rounded-md border border-dashed border-border px-2 py-2 text-[0.65rem] text-muted">
            No active payment methods are available. Add or activate one in the Payment Method Catalog first.
          </p>
        ) : null}
        {methods.map(method => (
          <ChatMethod
            key={method.id}
            account={account}
            exchange={exchange}
            method={method}
            templates={templates?.[method.id] ?? []}
            expanded={expandedID === method.id}
            onExpand={expand => setExpandedID(expand ? method.id : null)}
            drafts={drafts}
            onDrafts={setDrafts}
            report={setReport}
          />
        ))}
      </div>
    </CollapsibleSection>
  );
}

function ChatMethod({ account, exchange, method, templates, expanded, onExpand, drafts, onDrafts, report }: {
  account: TradingAccount;
  exchange: ChatExchange;
  method: PaymentMethodRow;
  templates: PaymentMethodChatTemplate[];
  expanded: boolean;
  onExpand: (expand: boolean) => void;
  drafts: Drafts;
  onDrafts: (drafts: Drafts) => void;
  report: (report: Report) => void;
}) {
  const queryClient = useQueryClient();
  const viewKey = `${account.id}:chatPaymentMethods:${method.id}`;
  const [direction, setDirection] = useViewState<Direction>(`${viewKey}:direction`, 'bid');
  const [editing, setEditing] = useViewState(`${viewKey}:editing`, false);
  const action = useAction();
  const template = templates.find(isTemplateFor(exchange, direction));
  const draftKey = `${method.id}:${direction}`;
  const draft = drafts[draftKey] ?? { template: template?.template ?? '', is_active: template?.is_active ?? true };
  const label = direction.toUpperCase();

  const store = (work: () => Promise<PaymentMethodChatTemplate[]>) => perform(action, report, async () => {
    const saved = await work();
    queryClient.setQueryData<TemplatesByMethod>(TEMPLATES_KEY, current => ({ ...current, [method.id]: saved }));
    setEditing(false);
    onDrafts({ ...drafts, [`${method.id}:bid`]: undefined, [`${method.id}:ask`]: undefined });
    return '';
  });
  const save = () => store(async () => (await updatePaymentMethodChatTemplate(method.id, exchange, {
    template: draft.template.trim(),
    is_active: draft.is_active,
    trade_direction: direction,
  })).chat_templates);
  const remove = () => store(async () => {
    await deletePaymentMethodChatTemplate(method.id, exchange, direction);
    const removed = isTemplateFor(exchange, direction);
    return templates.filter(candidate => !removed(candidate));
  });

  return (
    <div className="rounded-md border border-border bg-surface/40 p-2">
      <div className="flex items-center justify-between gap-2">
        <div className="min-w-0 text-xs">
          <span className="font-medium text-text">{method.name}</span>
          {template ? (
            <span className={`ml-2 text-[0.62rem] ${template.is_active ? 'text-green' : 'text-muted'}`}>
              {template.is_active ? 'template active' : 'template inactive'}
            </span>
          ) : <span className="ml-2 text-[0.62rem] text-muted">no template</span>}
        </div>
        <button
          type="button"
          className={compactButtonCls}
          onClick={() => {
            onExpand(!expanded);
            setEditing(false);
          }}
          disabled={action.busy}
        >
          {expanded ? 'Close' : 'Open'}
        </button>
      </div>
      {expanded ? (
        <Tabs.Root value={direction} onValueChange={value => setDirection(value as Direction)}>
          <Tabs.List className="mt-2 flex gap-1 border-b border-border" aria-label={`${method.name} template direction`}>
            {DIRECTIONS.map(option => (
              <Tabs.Trigger
                key={option}
                value={option}
                className={`rounded-t px-2 py-1 text-[0.62rem] font-medium uppercase ${option === 'bid' ? 'text-green' : 'text-red'} data-[state=active]:bg-surface data-[state=inactive]:opacity-60 data-[state=inactive]:hover:bg-surface data-[state=inactive]:hover:opacity-100`}
              >
                {option}
              </Tabs.Trigger>
            ))}
          </Tabs.List>
          <Tabs.Content value={direction} className="mt-2 grid gap-2">
            {editing ? (
              <TemplateEditor
                key={direction}
                method={method}
                exchange={exchange}
                visibilityKey={`chat:${draftKey}`}
                draft={draft}
                onChange={next => onDrafts({ ...drafts, [draftKey]: next })}
                busy={action.busy}
                onSave={save}
                onRemove={template ? remove : undefined}
              />
            ) : template ? (
              <>
                <p className="whitespace-pre-wrap break-words rounded border border-border bg-surface p-2 text-xs text-text">
                  {template.template}
                </p>
                <div className="flex justify-end">
                  <button type="button" className={compactButtonCls} onClick={() => setEditing(true)}>Edit {label} template</button>
                </div>
              </>
            ) : (
              <button type="button" className={compactPrimaryButtonCls} onClick={() => setEditing(true)}>Add new {label} template</button>
            )}
          </Tabs.Content>
        </Tabs.Root>
      ) : null}
    </div>
  );
}

function TemplateEditor({ method, exchange, visibilityKey, draft, onChange, busy, onSave, onRemove }: {
  method: PaymentMethodRow;
  exchange: ChatExchange;
  visibilityKey: string;
  draft: Draft;
  onChange: (draft: Draft) => void;
  busy: boolean;
  onSave: () => void;
  onRemove?: () => void;
}) {
  const { accounts, secrets } = useAccountsPanel();
  const textarea = useRef<HTMLTextAreaElement>(null);
  const linkedAccount = method.account_id == null ? undefined : accounts.find(candidate => candidate.id === method.account_id);
  const linkedBank = method.category === 'Bank'
    ? [...(linkedAccount?.bank_accounts ?? [])].sort((a, b) => Number(b.is_active) - Number(a.is_active) || a.id - b.id)[0]
    : undefined;
  const revealed = linkedAccount ? secrets.accounts[linkedAccount.id] : undefined;
  const revealedBank = revealed?.bank_accounts.find(candidate => candidate.id === linkedBank?.id);
  /** `stored` comes from the masked account: it tells whether there is a value at all. */
  const variables: { name: string; stored: unknown; value: string | null | undefined }[] = [
    { name: 'email', stored: linkedAccount?.email != null, value: revealed?.email },
    { name: 'phone', stored: linkedAccount?.phone != null, value: revealed?.phone },
    { name: 'payment_tag', stored: linkedAccount?.payment_tag != null, value: revealed?.payment_tag },
    ...(method.category === 'Bank' ? [
      { name: 'currency', stored: linkedBank?.currency, value: linkedBank?.currency },
      { name: 'owner_name', stored: linkedBank?.owner_name, value: revealedBank?.owner_name },
      { name: 'details_encrypted', stored: linkedBank && Object.keys(linkedBank.details).length > 0, value: revealedBank && JSON.stringify(revealedBank.details) },
    ] : []),
  ];
  const insertVariable = (name: string) => {
    const { selectionStart: start, selectionEnd: end } = textarea.current!;
    const placeholder = `{{${name}}}`;
    onChange({ ...draft, template: `${draft.template.slice(0, start)}${placeholder}${draft.template.slice(end)}` });
    requestAnimationFrame(() => {
      textarea.current?.focus();
      textarea.current?.setSelectionRange(start + placeholder.length, start + placeholder.length);
    });
  };

  return (
    <div className="grid gap-2 md:grid-cols-[minmax(10rem,0.8fr)_minmax(0,2fr)]">
      <div className="rounded border border-border bg-surface p-2">
        <div className="mb-1 text-[0.65rem] font-medium text-text">Variables</div>
        <div className="grid gap-1">
          {variables.map(({ name, stored, value }) => {
            const field = `${visibilityKey}:${name}`;
            const visible = linkedAccount !== undefined && secrets.isVisible(linkedAccount.id, field);
            const referenced = draft.template.includes(`{{${name}}}`);
            return (
              <div key={name} className={`flex min-w-0 items-start gap-1 rounded px-1 py-0.5 text-left text-[0.62rem] ${!stored ? 'text-muted opacity-60' : referenced ? 'text-green' : 'text-text'}`}>
                <button
                  type="button"
                  className="flex min-w-0 flex-1 items-start justify-between gap-2 text-left hover:text-text"
                  onClick={() => insertVariable(name)}
                  title={`Insert {{${name}}}`}
                >
                  <span className="shrink-0 font-mono">{name}:</span>
                  <span className="min-w-0 flex-1 whitespace-normal break-words" title={visible ? value ?? '' : undefined}>
                    {!stored ? 'not set' : visible ? value || '—' : '••••••••'}
                  </span>
                </button>
                <EyeButton
                  visible={visible}
                  label={name}
                  onToggle={() => { if (linkedAccount) secrets.toggleSecret(linkedAccount.id, field); }}
                  disabled={!linkedAccount || !stored || secrets.isRevealing(linkedAccount.id)}
                />
              </div>
            );
          })}
        </div>
      </div>
      <div className="grid gap-2">
        <textarea
          ref={textarea}
          className={`${compactInputCls} min-h-20 resize-y`}
          value={draft.template}
          placeholder="Please send {{amount}} {{currency}} via this payment method."
          onChange={event => onChange({ ...draft, template: event.target.value })}
        />
        <label className="inline-flex items-center gap-2 text-[0.65rem] text-muted">
          <input type="checkbox" checked={draft.is_active} onChange={event => onChange({ ...draft, is_active: event.target.checked })} />
          Use this template for {chatExchangeLabel(exchange)}
        </label>
        <div className="flex justify-end gap-1.5">
          {onRemove ? <button type="button" className={`${compactButtonCls} text-red`} onClick={onRemove} disabled={busy}>Remove</button> : null}
          <button type="button" className={compactPrimaryButtonCls} onClick={onSave} disabled={busy || !draft.template.trim()}>
            {busy ? 'Saving…' : 'Save template'}
          </button>
        </div>
      </div>
    </div>
  );
}
