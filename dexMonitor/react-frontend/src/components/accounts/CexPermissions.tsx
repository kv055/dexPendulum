import type { TradingAccount } from '../../types';

function formatPermissionLabel(name: string) {
  return name
    .split('_')
    .map(part => part.charAt(0).toUpperCase() + part.slice(1))
    .join(' ');
}

type PermStatus = 'granted' | 'denied' | 'unsupported';

// Canonical CEX permission order — mirrors accounthealth.CanonicalCEXPermissions.
const CANONICAL_PERMISSIONS = ['fetch_deposit_address', 'spot_trading', 'read_balances', 'withdraw', 'hedge_positions'];

// Coerce a stored permission value to a tri-state status. Legacy rows stored
// booleans (true→granted, false→denied) before the tri-state schema existed.
function toPermStatus(value: string | boolean): PermStatus {
  if (typeof value === 'boolean') return value ? 'granted' : 'denied';
  if (value === 'granted' || value === 'denied' || value === 'unsupported') return value;
  return value ? 'granted' : 'denied';
}

const PERM_STYLES: Record<PermStatus, { cls: string; mark: string; title?: string }> = {
  granted: { cls: 'border-green/40 bg-green/10 text-green', mark: '✓' },
  denied: { cls: 'border-red/40 bg-red/10 text-red', mark: '✗' },
  unsupported: { cls: 'border-border bg-surface text-muted', mark: '—', title: 'Not reported by this exchange' },
};

export function APIKeyPermissionChips({ permissions }: { permissions: Record<string, string | boolean> }) {
  const entries = Object.entries(permissions).sort(([left], [right]) => {
    const li = CANONICAL_PERMISSIONS.indexOf(left);
    const ri = CANONICAL_PERMISSIONS.indexOf(right);
    if (li !== -1 || ri !== -1) {
      return (li === -1 ? Infinity : li) - (ri === -1 ? Infinity : ri);
    }
    return left.localeCompare(right);
  });
  if (entries.length === 0) {
    return null;
  }
  return (
    <div className="flex flex-wrap gap-1">
      {entries.map(([name, value]) => {
        const style = PERM_STYLES[toPermStatus(value)];
        return (
          <span
            key={name}
            title={style.title}
            className={`rounded-full border px-1.5 py-0.5 text-[0.65rem] whitespace-nowrap ${style.cls}`}
          >
            {formatPermissionLabel(name)} {style.mark}
          </span>
        );
      })}
    </div>
  );
}


// Union of per-key permissions — mirrors AssessCEXPermissions (any grant wins).
function aggregateAPIKeyPermissions(apiKeys: TradingAccount['api_keys']): Record<string, PermStatus> {
  const combined: Record<string, PermStatus> = {};
  for (const permission of CANONICAL_PERMISSIONS) {
    let status: PermStatus = 'denied';
    let sawUnsupported = false;
    for (const key of apiKeys) {
      const raw = key.permissions?.[permission];
      if (raw === undefined || raw === null || raw === '') {
        continue;
      }
      const value = toPermStatus(raw);
      if (value === 'granted') {
        status = 'granted';
        break;
      }
      if (value === 'unsupported') {
        sawUnsupported = true;
      }
    }
    if (status !== 'granted' && sawUnsupported) {
      status = 'unsupported';
    }
    combined[permission] = status;
  }
  return combined;
}

export function AggregatedPermissionsRow({ apiKeys }: { apiKeys: TradingAccount['api_keys'] }) {
  const aggregated = aggregateAPIKeyPermissions(apiKeys);
  return (
    <div data-testid="aggregated-cex-permissions" className="rounded border border-border bg-surface/40 px-2 py-1.5 flex flex-wrap items-center gap-1.5">
      <span className="text-[0.65rem] text-text whitespace-nowrap font-medium">
        Permissions · {apiKeys.length} {apiKeys.length === 1 ? 'key' : 'keys'}
      </span>
      <div className="flex flex-wrap gap-1">
        {CANONICAL_PERMISSIONS.map(name => {
          const style = PERM_STYLES[aggregated[name] ?? 'denied'];
          return (
            <span
              key={name}
              title={style.title}
              className={`rounded-full border px-1.5 py-0.5 text-[0.65rem] whitespace-nowrap ${style.cls}`}
            >
              {formatPermissionLabel(name)} {style.mark}
            </span>
          );
        })}
      </div>
    </div>
  );
}
