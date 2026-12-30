import { createContext, useContext, useEffect, useMemo, useState, type Dispatch, type SetStateAction } from 'react';
import { useForm, type DefaultValues, type FieldValues, type UseFormProps } from 'react-hook-form';
import { errorMessage } from '../../api/client';
import { useAction } from '../../shared/queryClient';
import { revealTradingAccountCredentials, revealTradingAccountSecrets, updateAccount } from '../../utils/api';
import type { PaymentMethodRow, ServiceVersions, TradingAccount, TradingAccountCredentialReveal } from '../../types';
import { MASKED_SECRET } from './accountFormat';

export interface AccountsPanelContextValue {
  accounts: TradingAccount[];
  catalog: PaymentMethodRow[];
  serviceVersions: ServiceVersions | null;
  /** The message above the account list. */
  setError: (message: string | null) => void;
  reload: () => Promise<unknown>;
  secrets: RevealedSecrets;
  /** Open sections, open forms and picks. They outlive the account and tab that show them. */
  view: Record<string, unknown>;
  setView: Dispatch<SetStateAction<Record<string, unknown>>>;
  /** Unsaved form input by form key; see useDraftForm. */
  drafts: Map<string, unknown>;
}

/**
 * Data that a section loads on opening or on request. The panel removes it from
 * the query cache when it closes, so the next visit starts fresh.
 */
export const PANEL_DATA_KEY = 'accounts-panel';
export const onDemand = { staleTime: Infinity, gcTime: Infinity };

export const AccountsPanelContext = createContext<AccountsPanelContextValue | null>(null);

export function useAccountsPanel(): AccountsPanelContextValue {
  const value = useContext(AccountsPanelContext);
  if (!value) throw new Error('useAccountsPanel must be used inside the trading accounts panel');
  return value;
}

/** A useState that lives in the panel, so it survives closing the section, tab or account that uses it. */
export function useViewState<T>(key: string, initial: T): [T, (value: T) => void] {
  const { view, setView } = useAccountsPanel();
  return [
    key in view ? view[key] as T : initial,
    value => setView(current => ({ ...current, [key]: value })),
  ];
}

/** Runs a change to an account and reloads the accounts. A failure shows above the account list. */
export function useSave(accountId?: number) {
  const { setError, reload, secrets } = useAccountsPanel();
  const { run, busy } = useAction();
  const save = (work: () => Promise<unknown>) => run(async () => {
    setError(null);
    try {
      await work();
      if (accountId != null) secrets.forget(accountId);
      await reload();
    } catch (error) {
      setError(errorMessage(error, 'Trading accounts request failed'));
    }
  }, accountId);
  return { save, busy };
}

/** Changes only the activation flag; the masks keep the stored credentials. */
export function setAccountActive({ id, provider, category }: TradingAccount, is_active: boolean) {
  return updateAccount(id, { provider, category, email: MASKED_SECRET, password: MASKED_SECRET, phone: MASKED_SECRET, payment_tag: MASKED_SECRET, is_active });
}

export const newAccountDraftKey = (tab: string) => `new-account:${tab}`;

/**
 * A form whose unsaved input is kept in the panel under `key`, until the caller
 * deletes the draft after saving or cancelling. It validates on opening and on
 * every change.
 */
export function useDraftForm<T extends FieldValues>(key: string, options: UseFormProps<T, unknown, T>) {
  const { drafts } = useAccountsPanel();
  const form = useForm<T, unknown, T>({
    ...options,
    mode: 'onChange',
    defaultValues: drafts.get(key) as DefaultValues<T> | undefined ?? options.defaultValues,
  });
  const { subscribe, trigger } = form;
  useEffect(() => {
    void trigger();
    return subscribe({
      formState: { values: true },
      callback: ({ values }) => { drafts.set(key, values); },
    });
  }, [drafts, key, subscribe, trigger]);
  return form;
}

/**
 * The secrets that the operator revealed. They live in this state only, never
 * in the query cache, and are gone when the panel closes or the account changes.
 */
export function useRevealedSecrets(setError: (message: string | null) => void) {
  const [credentials, setCredentials] = useState<Record<number, TradingAccountCredentialReveal>>({});
  const [accounts, setAccounts] = useState<Record<number, TradingAccount>>({});
  const [visible, setVisible] = useState<Record<number, Record<string, boolean>>>({});
  const [revealing, setRevealing] = useState<Record<number, boolean>>({});

  return useMemo(() => {
    const reveal = async <T>(id: number, known: T | undefined, load: (id: number) => Promise<T>, store: Dispatch<SetStateAction<Record<number, T>>>) => {
      if (known) return known;
      setRevealing(current => ({ ...current, [id]: true }));
      try {
        const value = await load(id);
        store(current => ({ ...current, [id]: value }));
        return value;
      } finally {
        setRevealing(current => ({ ...current, [id]: false }));
      }
    };
    const revealCredentials = (id: number) => reveal(id, credentials[id], revealTradingAccountCredentials, setCredentials);
    const revealAccount = (id: number) => reveal(id, accounts[id], revealTradingAccountSecrets, setAccounts);
    const isVisible = (id: number, field: string) => visible[id]?.[field] === true;
    const toggle = async (id: number, field: string, source?: (id: number) => Promise<unknown>) => {
      const show = !isVisible(id, field);
      if (show && source) {
        setError(null);
        try {
          await source(id);
        } catch (error) {
          setError(errorMessage(error, 'Failed to reveal account secrets'));
          return;
        }
      }
      setVisible(current => ({ ...current, [id]: { ...current[id], [field]: show } }));
    };
    return {
      credentials,
      accounts,
      isVisible,
      isRevealing: (id: number) => revealing[id] === true,
      revealCredentials,
      revealAccount,
      /** Shows or hides a value that the page already has. */
      toggle: (id: number, field: string) => void toggle(id, field),
      toggleCredential: (id: number, field: keyof TradingAccountCredentialReveal) => void toggle(id, field, revealCredentials),
      toggleSecret: (id: number, field: string) => void toggle(id, field, revealAccount),
      /** Drops what was revealed, of one account or all, so an edit never starts from an old value. */
      forget: (id?: number) => {
        const drop = <T>(current: Record<number, T>) => Object.fromEntries(Object.entries(current).filter(([key]) => id != null && Number(key) !== id));
        setCredentials(drop);
        setAccounts(drop);
        setVisible(drop);
      },
    };
  }, [credentials, accounts, visible, revealing, setError]);
}

export type RevealedSecrets = ReturnType<typeof useRevealedSecrets>;
