import type { ReactNode } from 'react';
import { zodResolver } from '@hookform/resolvers/zod';
import { useWatch, type UseFormReturn } from 'react-hook-form';
import { z } from '../../shared/zod';
import {
  groupedCreatableProviders,
  isLndWalletProvider,
  providerOptionsForValue,
  showContactFieldsForProvider,
  showDexIdentitySections,
  usesAPIKeysAtCreate,
} from '../../features/trading/providerRegistry';
import { createAccount, createAPIKey, updateAccount } from '../../utils/api';
import { emailFormatError } from '../../utils/validators';
import type { TradingAccount } from '../../types';
import { newAccountDraftKey, useAccountsPanel, useDraftForm, useSave } from './accountsPanel';
import {
  apiKeyFormProfile,
  apiKeyPayloadExtras,
  compactButtonCls,
  compactInputCls,
  emptyAPIKeyForm,
  MASKED_SECRET,
  primaryButtonCls,
  textareaCls,
} from './accountFormat';

const accountFields = z.object({
  provider: z.string(),
  category: z.string(),
  email: z.string(),
  password: z.string(),
  phone: z.string(),
  payment_tag: z.string(),
  // Only used by providers that need API keys from the start.
  api_key: z.object({ name: z.string(), api_key: z.string(), api_secret: z.string(), passphrase: z.string(), is_active: z.boolean() }),
});
type AccountForm = z.infer<typeof accountFields>;

const required = (value: string, path: string[], context: z.RefinementCtx) => {
  if (!value.trim()) context.addIssue({ code: 'custom', path, message: 'Required' });
};
const validEmail = (value: string, context: z.RefinementCtx) => {
  const message = emailFormatError(value);
  if (message) context.addIssue({ code: 'custom', path: ['email'], message });
};

const showsContactFields = ({ category, provider }: AccountForm) => category === 'Bank' || showContactFieldsForProvider(provider);

const newAccountSchema = accountFields.superRefine((form, context) => {
  if (!form.provider) context.addIssue({ code: 'custom', path: ['provider'], message: 'Required' });
  if (showsContactFields(form)) validEmail(form.email, context);
  if (usesAPIKeysAtCreate(form.provider)) {
    required(form.api_key.api_key, ['api_key', 'api_key'], context);
    if (apiKeyFormProfile(form.provider).showSecret) required(form.api_key.api_secret, ['api_key', 'api_secret'], context);
  }
});

const editAccountSchema = (provider: string) => accountFields.superRefine((form, context) => {
  if (showDexIdentitySections(provider) && form.email !== MASKED_SECRET) validEmail(form.email, context);
  if (isLndWalletProvider(provider)) required(form.password, ['password'], context);
});

function AccountEditor({ form, providerOptions, contactFields, walletPassword = false, submitLabel, onSubmit, onCancel, onProviderChange, children }: {
  form: UseFormReturn<AccountForm, unknown, AccountForm>;
  /** The provider choices, or null for a free text field. */
  providerOptions: ReactNode | null;
  contactFields: boolean;
  walletPassword?: boolean;
  submitLabel: string;
  onSubmit: (form: AccountForm) => void;
  onCancel?: () => void;
  onProviderChange?: () => void;
  children?: ReactNode;
}) {
  const labelCls = 'grid min-w-0 gap-1 text-xs text-muted';
  const columns = contactFields
    ? 'md:grid-cols-[minmax(9rem,1.1fr)_minmax(9rem,1fr)_minmax(8rem,1fr)_minmax(7rem,0.8fr)_minmax(7rem,0.8fr)_auto]'
    : walletPassword ? 'md:grid-cols-[minmax(9rem,1.1fr)_minmax(9rem,1fr)_auto]' : 'md:grid-cols-[minmax(9rem,1.1fr)_auto]';
  const { isValid, errors } = form.formState;
  const provider = form.register('provider', { onChange: onProviderChange });
  return (
    <div className="grid gap-2">
      <div className={`grid items-end gap-2 ${columns}`}>
        <label className={labelCls}>
          <span>Provider</span>
          {providerOptions === null
            ? <input className={compactInputCls} placeholder="Bank name (e.g. N26, Sparkasse)" {...provider} />
            : <select className={compactInputCls} {...provider}>{providerOptions}</select>}
        </label>
        {contactFields ? (
          <>
            <label className={labelCls}>
              <span>Email</span>
              <input className={compactInputCls} placeholder="Optional" {...form.register('email')} />
              {errors.email ? <span className="text-[0.65rem] text-red">{errors.email.message}</span> : null}
            </label>
            <label className={labelCls}>
              <span>Password</span>
              <input className={compactInputCls} type="password" placeholder="Optional" {...form.register('password')} />
            </label>
            <label className={labelCls}>
              <span>Phone</span>
              <input className={compactInputCls} placeholder="Optional" {...form.register('phone')} />
            </label>
            <label className={labelCls}>
              <span>Payment Tag</span>
              <input className={compactInputCls} placeholder="e.g. revtag or Wise tag" {...form.register('payment_tag')} />
            </label>
          </>
        ) : walletPassword ? (
          <label className={labelCls}>
            <span>Wallet password</span>
            <input className={compactInputCls} type="password" placeholder="Required for LND" {...form.register('password')} />
          </label>
        ) : null}
        <div className="flex gap-1">
          {onCancel ? <button type="button" className={compactButtonCls} onClick={onCancel}>Cancel</button> : null}
          <button
            type="button"
            className={`${primaryButtonCls}${isValid ? '' : ' cursor-not-allowed opacity-50'}`}
            disabled={!isValid}
            onClick={() => void form.handleSubmit(onSubmit)()}
          >
            {submitLabel}
          </button>
        </div>
      </div>
      {children}
    </div>
  );
}

/** Edits the stored account. The list masks its secrets as '***'; an untouched mask is sent back and keeps the value. */
export function EditAccountForm({ account, onClose }: { account: TradingAccount; onClose: () => void }) {
  const { drafts } = useAccountsPanel();
  const { save } = useSave(account.id);
  const draftKey = `edit:account:${account.id}`;
  const form = useDraftForm<AccountForm>(draftKey, {
    defaultValues: {
      provider: account.provider,
      category: account.category,
      email: account.email ?? '',
      password: account.password ?? '',
      phone: account.phone ?? '',
      payment_tag: account.payment_tag ?? '',
      api_key: emptyAPIKeyForm(),
    },
    resolver: zodResolver(editAccountSchema(account.provider)),
  });
  const close = () => {
    drafts.delete(draftKey);
    onClose();
  };
  return (
    <AccountEditor
      form={form}
      providerOptions={providerOptionsForValue(account.provider).map(({ value, label }) => <option key={`${value}-${label}`} value={value} disabled={!value} hidden={!value}>{label}</option>)}
      contactFields={showDexIdentitySections(account.provider)}
      walletPassword={isLndWalletProvider(account.provider)}
      submitLabel="Save"
      onCancel={close}
      onSubmit={({ provider, category, email, password, phone, payment_tag }) => save(async () => {
        const payload = { provider, category, email, password, phone, payment_tag };
        // Infrastructure accounts that are not stored yet have a placeholder id.
        await (account.id > 0 ? updateAccount(account.id, payload) : createAccount(payload));
        close();
      })}
    />
  );
}

const NEW_ACCOUNT_CATEGORIES = {
  payment: ['Fiat Transmitter', 'Bank', 'Wallet addresses'],
  trading: ['DEX', 'CEX'],
};

const emptyAccount = (category = ''): AccountForm => ({ provider: '', category, email: '', password: '', phone: '', payment_tag: '', api_key: emptyAPIKeyForm() });

export function NewAccountForm({ tab, onClose }: { tab: keyof typeof NEW_ACCOUNT_CATEGORIES; onClose: () => void }) {
  const { drafts } = useAccountsPanel();
  const { save } = useSave();
  const form = useDraftForm<AccountForm>(newAccountDraftKey(tab), { defaultValues: emptyAccount(), resolver: zodResolver(newAccountSchema) });
  const [category, provider] = useWatch({ control: form.control, name: ['category', 'provider'] });
  const submit = ({ api_key: apiKey, ...account }: AccountForm) => save(async () => {
    const created = await createAccount({ ...account, category: account.category || undefined });
    if (usesAPIKeysAtCreate(account.provider) && apiKey.api_key.trim()) {
      await createAPIKey(created.id, {
        name: apiKey.name,
        api_key: apiKey.api_key,
        ...apiKeyPayloadExtras(apiKeyFormProfile(account.provider), apiKey),
        is_active: apiKey.is_active,
      });
    }
    drafts.delete(newAccountDraftKey(tab));
    onClose();
  });
  return (
    <div className="grid gap-2 rounded-lg border border-border bg-bg p-3">
      <div className={`grid items-start gap-2 ${category ? 'sm:grid-cols-[12rem_minmax(0,1fr)]' : ''}`}>
        <label className="grid min-w-0 gap-1 text-xs text-muted">
          <span>Category</span>
          <select className={compactInputCls} {...form.register('category', { onChange: event => form.reset(emptyAccount(event.target.value)) })}>
            <option value="" disabled hidden>Choose a category</option>
            {NEW_ACCOUNT_CATEGORIES[tab].map(option => <option key={option} value={option}>{option}</option>)}
          </select>
        </label>
        {category ? (
          <AccountEditor
            key={category}
            form={form}
            providerOptions={category === 'Bank' || category === 'Wallet addresses' ? null : (
              <>
                <option value="" disabled hidden>Please select provider</option>
                {groupedCreatableProviders(category).map(group => (
                  <optgroup key={group.category} label={group.category}>
                    {group.providers.map(({ value, label }) => <option key={value} value={value}>{label}</option>)}
                  </optgroup>
                ))}
              </>
            )}
            contactFields={category === 'Bank' || showContactFieldsForProvider(provider)}
            submitLabel="Add New Account"
            onProviderChange={() => form.setValue('api_key', emptyAPIKeyForm())}
            onSubmit={submit}
          >
            {usesAPIKeysAtCreate(provider) ? <APIKeyFields key={provider} form={form} provider={provider} /> : null}
          </AccountEditor>
        ) : null}
      </div>
    </div>
  );
}

function APIKeyFields({ form, provider }: { form: UseFormReturn<AccountForm, unknown, AccountForm>; provider: string }) {
  const profile = apiKeyFormProfile(provider);
  const labelCls = 'grid gap-1 text-xs text-muted';
  return (
    <div className="grid gap-2 rounded-md border border-border bg-surface p-2">
      <div className="text-xs font-semibold text-text">{profile.sectionTitle}</div>
      {profile.helpText ? <p className="text-[0.65rem] text-muted leading-relaxed">{profile.helpText}</p> : null}
      <div className="grid gap-1.5 md:grid-cols-2">
        {profile.showName ? (
          <label className={labelCls}>
            <span>Name</span>
            <input className={compactInputCls} placeholder="Optional label" {...form.register('api_key.name')} />
          </label>
        ) : null}
        <label className={`${labelCls} md:col-span-2`}>
          <span>{profile.keyLabel}</span>
          <textarea className={textareaCls} placeholder={profile.keyPlaceholder} {...form.register('api_key.api_key')} />
        </label>
        {profile.showSecret ? (
          <label className={`${labelCls} md:col-span-2`}>
            <span>{profile.secretLabel}</span>
            <textarea className={textareaCls} placeholder={profile.secretPlaceholder ?? undefined} {...form.register('api_key.api_secret')} />
          </label>
        ) : null}
        {profile.showPassphrase ? (
          <label className={`${labelCls} md:col-span-2`}>
            <span>Passphrase</span>
            <input className={compactInputCls} placeholder="Optional passphrase" {...form.register('api_key.passphrase')} />
          </label>
        ) : null}
        <label className={`flex items-center gap-2 text-xs text-muted ${profile.showName ? '' : 'md:col-span-2'}`}>
          <input type="checkbox" {...form.register('api_key.is_active')} />
          Active
        </label>
      </div>
    </div>
  );
}
