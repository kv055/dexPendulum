import type { ReactNode } from 'react';
import { zodResolver } from '@hookform/resolvers/zod';
import { useWatch, type DefaultValues, type FieldValues, type Path, type Resolver, type UseFormReturn } from 'react-hook-form';
import { z } from '../../shared/zod';
import { errorMessage } from '../../api/client';
import type { TradingAccount } from '../../types';
import {
  createAPIKey,
  createBankAccount,
  createPasskey,
  createSeed,
  createTOTPSecret,
  deleteAPIKey,
  deleteBankAccount,
  deletePasskey,
  deleteSeed,
  deleteTOTPSecret,
  updateAPIKey,
  updateBankAccount,
  updatePasskey,
  updateSeed,
  updateTOTPSecret,
} from '../../utils/api';
import { normalizePemInput, pemInputNeedsNormalization } from '../../utils/pemInput';
import { ibanFormatError } from '../../utils/validators';
import { CollapsibleSection, SecretField } from './AccountDetailPrimitives';
import { useAccountsPanel, useDraftForm, useSave, useViewState } from './accountsPanel';
import {
  apiKeyFormProfile,
  apiKeyPayloadExtras,
  compactButtonCls,
  compactInputCls,
  emptyAPIKeyForm,
  formatDate,
  textareaCls,
  type APIKeyFormState,
} from './accountFormat';
import { EyeButton, ResourceCard, SecretItem, SecretRevealValue } from './accountUi';
import { APIKeyPermissionChips } from './CexPermissions';

const MASK = '••••••••';

interface SectionProps<Item extends { id: number }, Form extends FieldValues> {
  account: TradingAccount;
  /** Names the section in the view-state and draft keys. */
  kind: string;
  title: string;
  newTitle: string;
  createLabel?: string;
  help?: string | null;
  /** A list without boxes around the entries. */
  flat?: boolean;
  emptyMessage: string;
  items: Item[];
  emptyForm: Form;
  resolver?: Resolver<Form, unknown, Form>;
  /** The list masks secrets as '***'. An untouched mask is sent back, which keeps the stored value. */
  toForm: (item: Item) => Form | Promise<Form>;
  create: (accountId: number, form: Form) => Promise<unknown>;
  update: (id: number, form: Form) => Promise<unknown>;
  remove: (id: number) => Promise<unknown>;
  fields: (form: UseFormReturn<Form, unknown, Form>) => ReactNode;
  /** `editor` is set while the item is edited; `actions` are its Edit and Del buttons. */
  renderItem: (item: Item, editor: ReactNode | null, actions: ReactNode) => ReactNode;
}

/** The list, add form and edit forms that every kind of stored credential shares. */
function CredentialSection<Item extends { id: number }, Form extends FieldValues>(section: SectionProps<Item, Form>) {
  const { account, kind, items } = section;
  const [open, setOpen] = useViewState(`${account.id}:${kind}`, false);
  const [adding, setAdding] = useViewState(`${account.id}:${kind}:new`, false);
  const toggleAdding = () => {
    setAdding(!adding);
    if (!adding) setOpen(true);
  };
  return (
    <CollapsibleSection
      title={section.title}
      count={items.length}
      open={open}
      onToggle={() => setOpen(!open)}
      actions={<button type="button" className={compactButtonCls} onClick={toggleAdding}>{adding ? 'Cancel' : 'Add'}</button>}
    >
      {section.help ? <p className="text-[0.65rem] text-muted leading-relaxed px-1">{section.help}</p> : null}
      {items.map(item => <CredentialItem key={item.id} item={item} section={section} />)}
      {adding ? (
        <div className={section.flat ? 'border-t border-border pt-2' : 'rounded-md border border-border bg-bg p-2'}>
          <div className="mb-1.5 text-xs font-semibold text-text">{section.newTitle}</div>
          <CredentialForm
            section={section}
            draftKey={`${account.id}:${kind}:new`}
            submitLabel={section.createLabel ?? 'Create'}
            submit={form => section.create(account.id, form)}
            onClose={() => setAdding(false)}
          />
        </div>
      ) : items.length === 0 ? (
        <div className="text-[0.65rem] text-muted px-1">{section.emptyMessage}</div>
      ) : null}
    </CollapsibleSection>
  );
}

function CredentialItem<Item extends { id: number }, Form extends FieldValues>({ item, section }: { item: Item; section: SectionProps<Item, Form> }) {
  const { drafts, setError, secrets } = useAccountsPanel();
  const { save } = useSave(section.account.id);
  const key = `edit:${section.kind}:${item.id}`;
  const [editing, setEditing] = useViewState(key, false);
  const startEdit = async () => {
    setError(null);
    try {
      drafts.set(key, await section.toForm(item));
      setEditing(true);
    } catch (error) {
      setError(errorMessage(error, 'Failed to reveal account secrets'));
    }
  };
  return section.renderItem(
    item,
    editing ? (
      <CredentialForm section={section} draftKey={key} submitLabel="Save" submit={form => section.update(item.id, form)} onClose={() => setEditing(false)} cancellable />
    ) : null,
    editing ? null : (
      <>
        <button type="button" className={compactButtonCls} onClick={() => void startEdit()} disabled={secrets.isRevealing(section.account.id)}>Edit</button>
        <button type="button" className={`${compactButtonCls} text-red`} onClick={() => save(() => section.remove(item.id))}>Del</button>
      </>
    ),
  );
}

function CredentialForm<Item extends { id: number }, Form extends FieldValues>({ section, draftKey, submitLabel, submit, onClose, cancellable = false }: {
  section: SectionProps<Item, Form>;
  draftKey: string;
  submitLabel: string;
  submit: (form: Form) => Promise<unknown>;
  onClose: () => void;
  cancellable?: boolean;
}) {
  const { drafts } = useAccountsPanel();
  const { save } = useSave(section.account.id);
  const form = useDraftForm<Form>(draftKey, {
    defaultValues: section.emptyForm as DefaultValues<Form>,
    resolver: section.resolver,
  });
  const close = () => {
    drafts.delete(draftKey);
    onClose();
  };
  const onSubmit = form.handleSubmit(values => save(async () => {
    await submit(values);
    close();
  }));
  return (
    <>
      {section.fields(form)}
      <div className={`mt-1.5 flex gap-1 ${cancellable ? '' : 'justify-end'}`}>
        <button type="button" className={compactButtonCls} disabled={Boolean(section.resolver) && !form.formState.isValid} onClick={() => void onSubmit()}>{submitLabel}</button>
        {cancellable ? <button type="button" className={compactButtonCls} onClick={close}>Cancel</button> : null}
      </div>
    </>
  );
}

function ActiveField<Form extends FieldValues & { is_active: boolean }>({ form, className = '' }: { form: UseFormReturn<Form, unknown, Form>; className?: string }) {
  return (
    <label className={`flex items-center gap-2 text-xs text-muted ${className}`}>
      <input type="checkbox" {...form.register('is_active' as Path<Form>)} />
      Active
    </label>
  );
}

function PemHint<Form extends FieldValues>({ form, name, className = '' }: { form: UseFormReturn<Form, unknown, Form>; name: Path<Form>; className?: string }) {
  const value = useWatch({ control: form.control, name });
  if (!pemInputNeedsNormalization(value)) return null;
  return <span className={`text-[0.62rem] text-yellow ${className}`} role="status">Contains escaped newlines (\n) as copied from JSON/env files — will be converted to real line breaks when saved.</span>;
}

function SecretText({ account, field, value, label }: { account: TradingAccount; field: string; value: string | undefined; label: string }) {
  const { secrets } = useAccountsPanel();
  const visible = secrets.isVisible(account.id, field);
  return (
    <div className="flex items-start gap-1">
      <pre className="min-w-0 flex-1 overflow-x-auto rounded border border-border bg-surface p-2 text-[0.65rem] text-text whitespace-pre-wrap break-all">{visible ? value : MASK}</pre>
      <EyeButton visible={visible} label={label} onToggle={() => secrets.toggleSecret(account.id, field)} disabled={secrets.isRevealing(account.id)} />
    </div>
  );
}

const shorten = (value: string, length: number) => (value.length > length ? `${value.slice(0, length)}…` : value);

export function TOTPSection({ account }: { account: TradingAccount }) {
  const { secrets } = useAccountsPanel();
  return (
    <CredentialSection
      account={account}
      kind="totp"
      title="TOTP Secrets"
      newTitle="New TOTP"
      emptyMessage="No TOTP secrets yet."
      items={account.totp_secrets}
      emptyForm={{ secret: '', is_active: true }}
      toForm={({ secret, is_active }) => ({ secret, is_active })}
      create={createTOTPSecret}
      update={updateTOTPSecret}
      remove={deleteTOTPSecret}
      fields={form => (
        <div className="grid gap-1.5">
          <textarea className={textareaCls} placeholder="TOTP secret" {...form.register('secret')} />
          <ActiveField form={form} />
        </div>
      )}
      renderItem={(item, editor, actions) => (
        <SecretItem
          forceOpen={!!editor}
          title={`Secret #${item.id}`}
          meta={item.is_active ? 'Active' : 'Inactive'}
          summary={shorten(item.secret, 48)}
          actions={actions}
        >
          {editor ?? (
            <div className="grid gap-1">
              <SecretText account={account} field={`totp:${item.id}`} label="TOTP secret" value={secrets.accounts[account.id]?.totp_secrets.find(({ id }) => id === item.id)?.secret} />
              <div className="text-[0.65rem] text-muted">Created {formatDate(item.created_at)}</div>
            </div>
          )}
        </SecretItem>
      )}
    />
  );
}

export function PasskeysSection({ account }: { account: TradingAccount }) {
  const { secrets } = useAccountsPanel();
  type PasskeyForm = typeof emptyForm;
  const emptyForm = { credential_id: '', rp_id: '', private_key_pkcs8: '', user_handle: '', sign_count: '0', is_active: true, last_used_at: '' };
  const payload = (form: PasskeyForm) => ({
    ...form,
    private_key_pkcs8: normalizePemInput(form.private_key_pkcs8).value,
    sign_count: Number(form.sign_count || 0),
    last_used_at: form.last_used_at || null,
  });
  return (
    <CredentialSection
      account={account}
      kind="passkeys"
      title="Passkeys"
      newTitle="New Passkey"
      emptyMessage="No passkeys yet."
      items={account.passkey_credentials}
      emptyForm={emptyForm}
      toForm={({ credential_id, rp_id, private_key_pkcs8, user_handle, sign_count, is_active, last_used_at }) => ({
        credential_id, rp_id, private_key_pkcs8, user_handle, sign_count: String(sign_count), is_active, last_used_at: last_used_at ?? '',
      })}
      create={(accountId, form) => createPasskey(accountId, payload(form))}
      update={(id, form) => updatePasskey(id, payload(form))}
      remove={deletePasskey}
      fields={form => (
        <div className="grid gap-1.5 md:grid-cols-2">
          <input className={compactInputCls} placeholder="Credential ID" {...form.register('credential_id')} />
          <input className={compactInputCls} placeholder="RP ID" {...form.register('rp_id')} />
          <input className={compactInputCls} placeholder="User handle" {...form.register('user_handle')} />
          <input className={compactInputCls} placeholder="Sign count" {...form.register('sign_count')} />
          <input className={`${compactInputCls} md:col-span-2`} placeholder="Last used at (ISO)" {...form.register('last_used_at')} />
          <ActiveField form={form} className="md:col-span-2" />
          <textarea className={`${textareaCls} md:col-span-2`} placeholder="Private key PKCS8" {...form.register('private_key_pkcs8')} />
          <PemHint form={form} name="private_key_pkcs8" className="md:col-span-2" />
        </div>
      )}
      renderItem={(item, editor, actions) => {
        const keyField = `passkey:${item.id}`;
        const idField = `${keyField}:credential-id`;
        const handleField = `${keyField}:user-handle`;
        const shown = (field: string) => secrets.isVisible(account.id, field);
        return (
          <SecretItem
            forceOpen={!!editor}
            title={item.rp_id || `Passkey #${item.id}`}
            meta={item.is_active ? 'Active' : 'Inactive'}
            summary="Passkey credential stored"
            actions={actions}
          >
            {editor ?? (
              <div className="grid gap-1 text-[0.65rem] text-muted sm:grid-cols-2">
                <div className="flex min-w-0 items-center gap-1 sm:col-span-2">
                  <span className="min-w-0 truncate"><span className="text-text">Credential:</span> {shown(idField) ? item.credential_id : MASK}</span>
                  <EyeButton visible={shown(idField)} label="passkey credential ID" onToggle={() => secrets.toggle(account.id, idField)} />
                </div>
                <div className="flex min-w-0 items-center gap-1">
                  <span className="min-w-0 truncate"><span className="text-text">User handle:</span> {item.user_handle ? (shown(handleField) ? item.user_handle : MASK) : '—'}</span>
                  {item.user_handle ? <EyeButton visible={shown(handleField)} label="passkey user handle" onToggle={() => secrets.toggle(account.id, handleField)} /> : null}
                </div>
                <div><span className="text-text">Sign count:</span> {item.sign_count}</div>
                <div><span className="text-text">Last used:</span> {formatDate(item.last_used_at)}</div>
                <div><span className="text-text">Created:</span> {formatDate(item.created_at)}</div>
                <div className="flex items-center gap-1 sm:col-span-2">
                  <span><span className="text-text">Private key:</span> {shown(keyField) ? secrets.accounts[account.id]?.passkey_credentials.find(({ id }) => id === item.id)?.private_key_pkcs8 : MASK}</span>
                  <EyeButton visible={shown(keyField)} label="passkey private key" onToggle={() => secrets.toggleSecret(account.id, keyField)} disabled={secrets.isRevealing(account.id)} />
                </div>
              </div>
            )}
          </SecretItem>
        );
      }}
    />
  );
}

export function SeedsSection({ account }: { account: TradingAccount }) {
  const { secrets } = useAccountsPanel();
  type SeedForm = { seed_phrase: string; wallet_created_at: string };
  const payload = (form: SeedForm) => ({ seed_phrase: form.seed_phrase, wallet_created_at: form.wallet_created_at || null });
  return (
    <CredentialSection
      account={account}
      kind="seeds"
      title="Seeds"
      newTitle="New Seed"
      emptyMessage="No seeds yet."
      items={account.seeds}
      emptyForm={{ seed_phrase: '', wallet_created_at: '' }}
      toForm={({ seed_phrase, wallet_created_at }) => ({ seed_phrase, wallet_created_at: wallet_created_at ?? '' })}
      create={(accountId, form) => createSeed(accountId, payload(form))}
      update={(id, form) => updateSeed(id, payload(form))}
      remove={deleteSeed}
      fields={form => (
        <div className="grid gap-1.5">
          <textarea className={textareaCls} placeholder="Seed phrase" {...form.register('seed_phrase')} />
          <input className={compactInputCls} placeholder="Wallet created at (ISO)" {...form.register('wallet_created_at')} />
        </div>
      )}
      renderItem={(item, editor, actions) => (
        <SecretItem forceOpen={!!editor} title={`Seed #${item.id}`} meta={formatDate(item.created_at)} summary={shorten(item.seed_phrase, 56)} actions={actions}>
          {editor ?? (
            <div className="grid gap-1">
              <SecretText account={account} field={`seed:${item.id}`} label="seed phrase" value={secrets.accounts[account.id]?.seeds.find(({ id }) => id === item.id)?.seed_phrase} />
              <div className="text-[0.65rem] text-muted">Wallet created: {formatDate(item.wallet_created_at)}</div>
            </div>
          )}
        </SecretItem>
      )}
    />
  );
}

export function APIKeysSection({ account }: { account: TradingAccount }) {
  const { secrets } = useAccountsPanel();
  const profile = apiKeyFormProfile(account.provider);
  const payload = (form: APIKeyFormState) => ({
    name: form.name,
    api_key: form.api_key,
    ...apiKeyPayloadExtras(profile, form),
    is_active: form.is_active,
  });
  return (
    <CredentialSection
      account={account}
      kind="apiKeys"
      title={profile.sectionTitle}
      newTitle={profile.newTitle}
      createLabel={profile.createLabel.replace('Create ', '')}
      help={profile.helpText}
      flat
      emptyMessage={profile.emptyMessage}
      items={account.api_keys}
      emptyForm={emptyAPIKeyForm()}
      toForm={({ name, api_key, api_secret, passphrase, is_active }) => ({ name, api_key, api_secret: api_secret ?? '', passphrase: passphrase ?? '', is_active })}
      create={(accountId, form) => createAPIKey(accountId, payload(form))}
      update={(id, form) => updateAPIKey(id, payload(form))}
      remove={deleteAPIKey}
      fields={form => (
        <div className="grid gap-1.5 md:grid-cols-2">
          {profile.showName ? <input className={compactInputCls} placeholder="Name" {...form.register('name')} /> : null}
          <ActiveField form={form} className={profile.showName ? '' : 'md:col-span-2'} />
          <label className="grid gap-1 text-xs text-muted md:col-span-2">
            <span>{profile.keyLabel}</span>
            <textarea className={textareaCls} placeholder={profile.keyPlaceholder} {...form.register('api_key')} />
          </label>
          {profile.showSecret ? (
            <label className="grid gap-1 text-xs text-muted md:col-span-2">
              <span>{profile.secretLabel}</span>
              <textarea className={textareaCls} placeholder={profile.secretPlaceholder ?? undefined} {...form.register('api_secret')} />
              <PemHint form={form} name="api_secret" />
            </label>
          ) : null}
          {profile.showPassphrase ? <input className={`${compactInputCls} md:col-span-2`} placeholder="Passphrase" {...form.register('passphrase')} /> : null}
        </div>
      )}
      renderItem={(item, editor, actions) => {
        const revealed = secrets.accounts[account.id]?.api_keys.find(({ id }) => id === item.id);
        const secretValue = (field: string, label: string, value: string | null | undefined, revealLabel: string) => (
          <SecretRevealValue
            label={label}
            value={value}
            visible={secrets.isVisible(account.id, `api-key:${item.id}:${field}`)}
            onToggle={() => secrets.toggleSecret(account.id, `api-key:${item.id}:${field}`)}
            disabled={secrets.isRevealing(account.id)}
            revealLabel={revealLabel}
          />
        );
        return (
          <SecretItem
            forceOpen={!!editor}
            title={profile.showName ? item.name : (item.name.trim() || profile.itemTitleFallback)}
            meta={item.is_active ? 'Active' : 'Inactive'}
            footer={(item.permissions && Object.keys(item.permissions).length > 0) || item.permission_check_error ? (
              <div className="flex flex-wrap items-center gap-1.5">
                <span className="text-[0.65rem] text-text whitespace-nowrap">
                  Validation
                  {item.permissions_checked_at ? ` · checked ${formatDate(item.permissions_checked_at)}` : ''}
                </span>
                <APIKeyPermissionChips permissions={item.permissions ?? {}} />
                {item.permission_check_error ? <span className="basis-full text-[0.65rem] text-red">{item.permission_check_error}</span> : null}
              </div>
            ) : null}
            flat
            actions={actions}
          >
            {editor ?? (
              <div className="grid gap-1 text-[0.65rem] text-muted">
                <div className="grid gap-1.5 sm:grid-cols-2">
                  <div className="sm:col-span-2">{secretValue('key', profile.keyLabel, revealed?.api_key, 'API key')}</div>
                  {profile.showSecret && item.api_secret ? secretValue('secret', profile.secretLabel ?? 'API secret', revealed?.api_secret, 'API secret') : null}
                  {profile.showPassphrase && item.passphrase ? secretValue('passphrase', 'Passphrase', revealed?.passphrase, 'passphrase') : null}
                </div>
                <div>Created {formatDate(item.created_at)} · Updated {formatDate(item.updated_at)}</div>
              </div>
            )}
          </SecretItem>
        );
      }}
    />
  );
}

const bankAccountSchema = z.object({
  label: z.string(),
  owner_name: z.string(),
  currency: z.string(),
  country: z.string(),
  // An empty IBAN is allowed; anything typed must be a valid one.
  iban: z.string().superRefine((value, context) => {
    const message = value.trim() ? ibanFormatError(value) : null;
    if (message) context.addIssue({ code: 'custom', message });
  }),
  bic: z.string(),
  is_active: z.boolean(),
});
type BankAccountForm = z.infer<typeof bankAccountSchema>;

export function BankAccountsSection({ account }: { account: TradingAccount }) {
  const { secrets } = useAccountsPanel();
  const payload = ({ iban, bic, label, country, ...form }: BankAccountForm) => ({
    ...form,
    label: label || null,
    country: country || null,
    scheme: 'iban_bic',
    details: { iban, bic },
  });
  const upperCase = (form: UseFormReturn<BankAccountForm, unknown, BankAccountForm>, name: 'currency' | 'country') => form.register(name, {
    onChange: event => form.setValue(name, event.target.value.toUpperCase()),
  });
  return (
    <CredentialSection
      account={account}
      kind="bankAccounts"
      title="Bank Accounts"
      newTitle="New Bank Account"
      emptyMessage="No bank accounts yet."
      items={account.bank_accounts}
      emptyForm={{ label: '', owner_name: '', currency: 'EUR', country: 'DE', iban: '', bic: '', is_active: true }}
      resolver={zodResolver(bankAccountSchema)}
      toForm={async item => {
        const revealed = (await secrets.revealAccount(account.id)).bank_accounts.find(({ id }) => id === item.id) ?? item;
        return {
          label: item.label ?? '',
          owner_name: revealed.owner_name,
          currency: item.currency,
          country: item.country ?? '',
          iban: revealed.details.iban ?? item.details.iban ?? '',
          bic: revealed.details.bic ?? item.details.bic ?? '',
          is_active: item.is_active,
        };
      }}
      create={(accountId, form) => createBankAccount(accountId, payload(form))}
      update={(id, form) => updateBankAccount(id, payload(form))}
      remove={deleteBankAccount}
      fields={form => (
        <div className="grid gap-1.5">
          <input className={compactInputCls} placeholder="Label (optional)" {...form.register('label')} />
          <input className={compactInputCls} placeholder="Owner name" {...form.register('owner_name')} />
          <div className="grid gap-1.5 md:grid-cols-2">
            <div className="grid gap-1">
              <input className={compactInputCls} placeholder="IBAN" {...form.register('iban')} />
              {form.formState.errors.iban ? <span className="text-[0.65rem] text-red">{form.formState.errors.iban.message}</span> : null}
            </div>
            <input className={compactInputCls} placeholder="BIC" {...form.register('bic')} />
            <input className={compactInputCls} placeholder="Currency (EUR)" {...upperCase(form, 'currency')} />
            <input className={compactInputCls} placeholder="Country (DE)" {...upperCase(form, 'country')} />
          </div>
          <ActiveField form={form} />
        </div>
      )}
      renderItem={(item, editor, actions) => {
        const revealed = secrets.accounts[account.id]?.bank_accounts.find(({ id }) => id === item.id);
        const secretRow = (key: string, label: ReactNode, value: string | undefined) => (
          <div key={key} className="flex items-center justify-between gap-2">
            {label}
            <SecretField
              value={value}
              visible={secrets.isVisible(account.id, `bank:${item.id}:${key}`)}
              revealing={secrets.isRevealing(account.id)}
              onToggle={() => secrets.toggleSecret(account.id, `bank:${item.id}:${key}`)}
              copyable
            />
          </div>
        );
        return (
          <ResourceCard title={item.label ?? `Account #${item.id}`}>
            {editor ?? (
              <div className="grid gap-1 text-xs text-muted sm:grid-cols-2">
                {secretRow('owner', <span className="text-text">Owner:</span>, revealed?.owner_name)}
                {Object.keys(item.details).map(key => secretRow(key, <span className="capitalize text-text">{key.replace(/_/g, ' ')}:</span>, revealed?.details[key]))}
                <div><span className="text-text">Currency:</span> {item.currency}{item.country ? ` · ${item.country}` : ''}</div>
                <div><span className="text-text">Active:</span> {item.is_active ? 'Yes' : 'No'}</div>
                <div className="flex gap-1 mt-1 sm:col-span-2">{actions}</div>
              </div>
            )}
          </ResourceCard>
        );
      }}
    />
  );
}
