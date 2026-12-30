import { useState, type ReactNode } from 'react';
import type { TradingAccount } from '../../types';
import { formatDate } from './accountFormat';

export function BackupField({
  title,
  meta,
  children,
}: {
  title: string;
  meta?: string;
  children: ReactNode;
}) {
  return (
    <div className="rounded border border-border bg-bg px-2 py-1.5 grid gap-1">
      <div className="flex items-center justify-between gap-2">
        <span className="text-xs font-medium text-text">{title}</span>
        {meta ? <span className="text-[0.65rem] text-muted">{meta}</span> : null}
      </div>
      {children}
    </div>
  );
}

export function SecretItem({
  title,
  meta,
  summary,
  footer,
  children,
  actions,
  forceOpen = false,
  flat = false,
}: {
  title: string;
  meta?: string;
  summary?: string;
  footer?: ReactNode;
  children: ReactNode;
  actions?: ReactNode;
  forceOpen?: boolean;
  flat?: boolean;
}) {
  const [open, setOpen] = useState(false);
  const isOpen = forceOpen || open;
  return (
    <div className={flat ? "border-b border-border last:border-b-0" : "rounded border border-border bg-bg"}>
      <div className="flex items-center gap-1.5 px-2 py-1">
        <button
          type="button"
          className="flex min-w-0 flex-1 items-center gap-1.5 text-left"
          onClick={() => setOpen(prev => !prev)}
        >
          <span className="shrink-0 text-[0.55rem] text-muted">{isOpen ? '▼' : '▶'}</span>
          <span className="truncate text-xs font-medium text-text">{title}</span>
          {meta ? <span className="hidden truncate text-[0.65rem] text-muted sm:inline">{meta}</span> : null}
        </button>
        {actions ? <div className="flex shrink-0 gap-1">{actions}</div> : null}
      </div>
      {!isOpen && summary ? (
        <div className="border-t border-border px-2 py-1 text-[0.65rem] text-muted truncate">{summary}</div>
      ) : null}
      {footer ? <div className="border-t border-border px-2 py-1.5">{footer}</div> : null}
      {isOpen ? <div className="border-t border-border px-2 py-1.5 grid gap-1.5">{children}</div> : null}
    </div>
  );
}

export function SecretRevealValue({
  label,
  value,
  visible,
  onToggle,
  disabled,
  revealLabel,
}: {
  label?: string;
  value: string | null | undefined;
  visible: boolean;
  onToggle: () => void;
  disabled: boolean;
  revealLabel: string;
}) {
  const actionLabel = visible ? `Hide ${revealLabel}` : `Show ${revealLabel}`;
  return (
    <div className="min-w-0">
      {label ? <div className="mb-0.5 text-muted">{label}</div> : null}
      <div className="relative min-w-0">
        <button
          type="button"
          className="absolute left-0 top-1/2 inline-flex h-7 w-7 -translate-y-1/2 items-center justify-center rounded-md border border-border bg-bg text-sm text-muted transition hover:bg-surface hover:text-text disabled:cursor-wait disabled:opacity-50"
          aria-label={actionLabel}
          title={actionLabel}
          onClick={onToggle}
          disabled={disabled}
        >
          👁
        </button>
        <code className="block min-h-7 break-all py-1 pl-9 font-mono text-text">
          {visible ? value || '—' : '••••••••'}
        </code>
      </div>
    </div>
  );
}

export function ResourceCard({
  title,
  meta,
  children,
}: {
  title: string;
  meta?: string;
  children: ReactNode;
}) {
  return (
    <div className="rounded-md border border-border bg-bg p-2">
      <div className="mb-1.5 flex items-center justify-between gap-2">
        <div className="min-w-0">
          <div className="text-xs font-semibold text-text">{title}</div>
          {meta ? <div className="text-[0.65rem] text-muted">{meta}</div> : null}
        </div>
      </div>
      {children}
    </div>
  );
}

export function EyeButton({ visible, label, onToggle, disabled = false }: { visible: boolean; label: string; onToggle: () => void; disabled?: boolean }) {
  return (
    <button type="button" className="shrink-0 text-muted hover:text-text disabled:cursor-not-allowed disabled:opacity-50" aria-label={`${visible ? 'Hide' : 'Show'} ${label}`} onClick={onToggle} disabled={disabled}>👁</button>
  );
}

export function HealthBadge({ account, compact = false }: { account: TradingAccount; compact?: boolean }) {
  const cls = account.is_healthy
    ? 'border-green/40 bg-green/10 text-green'
    : 'border-red/40 bg-red/10 text-red';
  const sizeCls = compact ? 'px-1.5 py-0.5 text-[0.65rem]' : 'px-2 py-1 text-xs';
  return (
    <span className={`rounded-full border font-medium ${sizeCls} ${cls}`} title={`Last health check: ${formatDate(account.last_health_check)}`}>
      {account.is_healthy ? 'Healthy' : 'Unhealthy'}
    </span>
  );
}
