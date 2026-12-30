import { useEffect, useMemo, useState, type ReactNode } from 'react';
import {
  fetchPhonePushSetup,
  revealPhonePushSecrets,
  type PhonePushSecrets,
  type PhonePushSetup,
} from '../api/communication';
import { LocalQrCode } from './LocalQrCode';

const notifyBody = '{"app":"<bank-app>","title":"<notification-title>","text":"<notification-text>","time":"<optional-ISO-8601>"}';
const heartbeatBody = '{"device_id":"<stable-phone-name>"}';
// MacroDroid Magic Text: posting app and the time (ms) the notification was
// posted. https://macrodroidforum.com/wiki/index.php/Magic_text
const notificationEventId = '{not_app_package}-{not_timestamp}';
type CallbackHistoryFilter = 'all' | 'heartbeat' | 'payment';

function PhoneIcon() {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className="size-5 fill-none stroke-current stroke-[1.7]">
      <rect x="6.5" y="2.5" width="11" height="19" rx="2.2" />
      <path d="M9.5 5h5M10.5 18.5h3" />
      <path d="M9 9.5h6v5H9z" className="opacity-60" />
    </svg>
  );
}

function CopyButton({ value, label = 'Copy' }: { value: string; label?: string }) {
  const [copied, setCopied] = useState(false);

  async function handleCopy() {
    await navigator.clipboard.writeText(value);
    setCopied(true);
    window.setTimeout(() => setCopied(false), 1400);
  }

  return (
    <button
      type="button"
      onClick={() => void handleCopy()}
      className="shrink-0 rounded-md border border-blue/25 bg-blue/5 px-2 py-1 text-[0.6rem] font-medium text-blue transition hover:border-blue/50 hover:bg-blue/10"
    >
      {copied ? 'Copied ✓' : label}
    </button>
  );
}

function Step({ number, title, children }: { number: number; title: string; children: ReactNode }) {
  return (
    <li className="relative grid grid-cols-[1.7rem_1fr] gap-2.5 pb-4 last:pb-0">
      <span className="absolute left-[0.82rem] top-6 h-[calc(100%-1rem)] w-px bg-blue/20 last:hidden" />
      <span className="relative z-10 flex size-7 items-center justify-center rounded-full border border-blue/35 bg-blue/10 text-[0.65rem] font-semibold text-blue">
        {number}
      </span>
      <div className="pt-0.5">
        <p className="text-[0.72rem] font-medium text-text">{title}</p>
        <div className="mt-0.5 text-[0.65rem] leading-relaxed text-muted">{children}</div>
      </div>
    </li>
  );
}

function InlineValue({ children, copyValue }: { children: ReactNode; copyValue: string }) {
  return (
    <span className="mt-1.5 flex min-w-0 items-center gap-2 rounded-md border border-border/80 bg-bg/70 px-2 py-1.5">
      <code className="min-w-0 flex-1 truncate text-[0.61rem] text-text">{children}</code>
      <CopyButton value={copyValue} />
    </span>
  );
}

function SetupGuide({
  setup,
  secrets,
  busy,
  onReveal,
}: {
  setup: PhonePushSetup;
  secrets: PhonePushSecrets | null;
  busy: boolean;
  onReveal: () => void;
}) {
  return (
    <ol className="mt-4">
      <Step number={1} title="Give notification access">
        Allow MacroDroid to read notifications, exclude it from battery optimisation, and permit background data.
      </Step>
      <Step number={2} title="Create a Notification Received trigger">
        Filter the trigger to the banking apps you trust. Use MacroDroid notification Magic Text for app, title, and text.
      </Step>
      <Step number={3} title="Reveal request-header secrets">
        Add the shared value below as the `X-Webhook-Secret` header parameter in each HTTP Request action.
        {!secrets ? (
          <button
            type="button"
            disabled={busy}
            onClick={onReveal}
            className="mt-2 rounded-md bg-blue px-2.5 py-1.5 text-[0.62rem] font-semibold text-white shadow-sm transition hover:brightness-110 disabled:opacity-50"
          >
            Reveal header secrets
          </button>
        ) : (
          <div className="mt-2 space-y-2">
            <div>
              <p className="text-[0.58rem] font-medium text-muted">Shared callback header value</p>
              <InlineValue copyValue={secrets.shared_secret}>{secrets.shared_secret}</InlineValue>
            </div>
          </div>
        )}
      </Step>
      <Step number={4} title="Forward matching notifications">
        Add an HTTP Request action using POST, the shared header secret above, and an <code>X-Event-ID</code> header set to <code>{notificationEventId}</code>. It is unique per notification, so repeat payments with identical text are not discarded as duplicates, and MacroDroid will reuse it when it retries.
        <InlineValue copyValue={setup.notify_url}>{setup.notify_url}</InlineValue>
      </Step>
      <Step number={5} title="Keep the phone online">
        Create a separate five-minute timer that POSTs the heartbeat payload with the shared header secret. Run it once from the physical phone.
        <InlineValue copyValue={setup.heartbeat_url}>{setup.heartbeat_url}</InlineValue>
      </Step>
    </ol>
  );
}

function SecretRow({
  label,
  configured,
  value,
  note,
}: {
  label: string;
  configured: boolean;
  value?: string;
  note?: string;
}) {
  const displayed = value || (configured ? '••••••••••••••••••••••••' : 'Not configured');

  return (
    <div className="grid gap-1 border-b border-border/70 py-2.5 last:border-0 sm:grid-cols-[9.5rem_1fr_auto] sm:items-center">
      <span className="text-[0.62rem] font-medium text-muted">{label}</span>
      <div className="min-w-0">
        <code className={`block truncate text-[0.63rem] ${configured ? 'text-text' : 'text-amber-600'}`}>{displayed}</code>
        {note ? <span className="text-[0.58rem] text-muted">{note}</span> : null}
      </div>
      {value ? <CopyButton value={value} label="Copy secret" /> : null}
    </div>
  );
}

function TechnicalRow({ label, value }: { label: string; value: string }) {
  return (
    <div className="grid gap-1 border-b border-border/70 py-2 last:border-0 sm:grid-cols-[8rem_1fr_auto] sm:items-center">
      <span className="text-[0.6rem] font-medium uppercase tracking-wide text-muted">{label}</span>
      <code className="min-w-0 break-all text-[0.61rem] text-text">{value}</code>
      <CopyButton value={value} />
    </div>
  );
}

export function PhonePushSetupSection() {
  const [setup, setSetup] = useState<PhonePushSetup | null>(null);
  const [secrets, setSecrets] = useState<PhonePushSecrets | null>(null);
  const [activeTab, setActiveTab] = useState<'setup' | 'status'>('setup');
  const [setupMethod, setSetupMethod] = useState<'macrodroid' | 'relay'>('macrodroid');
  const [callbackHistoryFilter, setCallbackHistoryFilter] = useState<CallbackHistoryFilter>('all');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(true);

  async function load() {
    setBusy(true);
    setError('');
    try {
      setSetup(await fetchPhonePushSetup());
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  // Initial load: the same request as load(), with state set only once it
  // settles. busy starts true, so the controls are disabled until then.
  useEffect(() => {
    let active = true;
    fetchPhonePushSetup()
      .then(s => { if (active) setSetup(s); }, err => { if (active) setError(err instanceof Error ? err.message : String(err)); })
      .finally(() => { if (active) setBusy(false); });
    return () => { active = false; };
  }, []);

  async function reveal() {
    setBusy(true);
    setError('');
    try {
      setSecrets(await revealPhonePushSecrets());
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  const qrPayload = useMemo(() => {
    if (!setup) return '';
    return `DEXARB PHONE PAYMENT MONITORING
Setup reference — not a MacroDroid import.
Reveal the secrets in DexArb → Connection details. Never share them.

PAYMENT NOTIFICATION MACRO
1. Add Macro.
2. Trigger: Device Events → Notification Received.
   Select only trusted banking apps. Enable Prevent multiple triggers if needed.
3. Action: Web Interactions → HTTP Request.
   Method: POST
   URL: ${setup.notify_url}
   Content type: application/json
   Header: X-Webhook-Secret = <Notification secret>
   Header: X-Event-ID = ${notificationEventId}
   (Unique per notification; reused when a request is retried. Keeps repeat payments with identical text apart.)
   Body: {"app":"{not_app_name}","title":"{not_title}","text":"{notification}"}
4. Save and test with a harmless real notification. Use MacroDroid's Magic Text picker for the values above.

PHONE HEARTBEAT MACRO
1. Add a second Macro.
2. Trigger: Date/Time → Regular Interval → every 5 minutes.
3. Action: Web Interactions → HTTP Request.
   Method: POST
   URL: ${setup.heartbeat_url}
   Content type: application/json
   Header: X-Webhook-Secret = <Heartbeat secret>
   Body: {"device_id":"payment-phone"}
4. Save and run it once manually. DexArb should show Phone online.

PHONE SETTINGS
• Grant Notification Access to MacroDroid.
• Exclude it from battery optimisation and allow background data/activity.
• Keep the payment and heartbeat macros separate.`;
  }, [setup]);

  const pairingQrPayload = useMemo(() => {
    if (!setup || !secrets?.shared_secret) return '';
    return JSON.stringify({
      v: 2,
      type: 'pushpush-pairing',
      notify_url: setup.notify_url,
      heartbeat_url: setup.heartbeat_url,
      secret: secrets.shared_secret,
      payment_methods: setup.payment_methods ?? [],
    });
  }, [setup, secrets]);

  const lastSeen = setup?.last_seen ? new Date(setup.last_seen).toLocaleString() : 'No check-in yet';
  const filteredCallbackHistory = useMemo(
    () => (setup?.callback_history ?? []).filter(attempt => (
      callbackHistoryFilter === 'all'
      || (callbackHistoryFilter === 'heartbeat' && attempt.endpoint === 'phone-heartbeat')
      || (callbackHistoryFilter === 'payment' && attempt.endpoint === 'notify')
    )),
    [setup?.callback_history, callbackHistoryFilter],
  );

  return (
    <section className="h-fit overflow-hidden rounded-xl border border-blue/30 bg-surface shadow-[0_12px_32px_rgba(0,0,0,0.08)]">
      <header className="relative overflow-hidden border-b border-blue/20 bg-linear-to-r from-blue/15 via-blue/7 to-transparent px-4 py-3.5">
        <div className="pointer-events-none absolute -right-8 -top-12 size-36 rounded-full bg-blue/10 blur-2xl" />
        <div className="relative flex flex-wrap items-center justify-between gap-3">
          <div className="flex min-w-0 items-center gap-3">
            <span className="flex size-9 shrink-0 items-center justify-center rounded-xl bg-blue text-white shadow-sm">
              <PhoneIcon />
            </span>
            <div className="min-w-0">
              <div className="flex items-center gap-2">
                <h3 className="text-sm font-semibold text-text">Phone payment monitoring</h3>
                <span className="rounded-full border border-blue/25 bg-blue/10 px-1.5 py-0.5 text-[0.52rem] font-semibold uppercase tracking-wider text-blue">
                  Android
                </span>
              </div>
              <p className="mt-0.5 text-[0.65rem] text-muted">Turn selected banking notifications into verified payment signals.</p>
            </div>
          </div>
          <div className="flex items-center gap-2">
            {setup ? (
              <span className={`flex items-center gap-1.5 rounded-full border px-2.5 py-1 text-[0.62rem] font-medium ${
                setup.online
                  ? 'border-green/30 bg-green/10 text-green'
                  : 'border-amber-500/30 bg-amber-500/10 text-amber-600'
              }`}>
                <span className={`size-1.5 rounded-full ${setup.online ? 'bg-green shadow-[0_0_0_3px_rgba(63,185,80,0.15)]' : 'bg-amber-500'}`} />
                {setup.online ? 'Phone online' : 'Awaiting phone'}
              </span>
            ) : null}
            <button
              type="button"
              onClick={() => void load()}
              disabled={busy}
              className="rounded-md border border-border/80 bg-surface/70 px-2.5 py-1 text-[0.62rem] text-muted transition hover:border-blue/40 hover:text-blue disabled:opacity-50"
            >
              {busy ? 'Refreshing…' : 'Refresh'}
            </button>
          </div>
        </div>
      </header>

      <div className="p-4">
        {error ? <p className="mb-3 rounded-lg border border-red/30 bg-red/5 px-3 py-2 text-[0.65rem] text-red">{error}</p> : null}

        {!setup ? (
          <div className="grid min-h-36 place-items-center text-xs text-muted">{busy ? 'Loading phone setup…' : 'Phone setup is unavailable.'}</div>
        ) : (
          <>
            <div className="grid grid-cols-3 gap-x-2">
              <div className="flex min-w-0 items-baseline gap-1">
                <span className="shrink-0 text-[0.43rem] font-semibold uppercase tracking-wide text-muted">Connection</span>
                <p className={`truncate text-[0.55rem] font-medium ${setup.online ? 'text-green' : 'text-text'}`}>
                  {setup.online ? setup.device_id || 'Connected phone' : 'Not connected'}
                </p>
              </div>
              <div className="flex min-w-0 items-baseline gap-1">
                <span className="shrink-0 text-[0.43rem] font-semibold uppercase tracking-wide text-muted">Last heartbeat</span>
                <p className="truncate text-[0.55rem] font-medium text-text">{lastSeen}</p>
              </div>
              <div className="flex min-w-0 items-baseline gap-1">
                <span className="shrink-0 text-[0.43rem] font-semibold uppercase tracking-wide text-muted">Offline after</span>
                <p className="truncate text-[0.55rem] font-medium text-text">{Math.round(setup.max_age_seconds / 60)} minutes</p>
              </div>
            </div>

            {setup.heartbeat_status_error ? (
              <p className="mt-2.5 rounded-lg border border-amber-500/25 bg-amber-500/5 px-3 py-2 text-[0.63rem] text-amber-600">
                {setup.heartbeat_status_error}
              </p>
            ) : null}

            <div className="mt-5 flex border-b border-border">
              {(['setup', 'status'] as const).map(tab => (
                <button
                  key={tab}
                  type="button"
                  onClick={() => setActiveTab(tab)}
                  className={`border-b-2 px-3 py-2 text-[0.64rem] font-medium transition ${
                    activeTab === tab
                      ? 'border-blue text-blue'
                      : 'border-transparent text-muted hover:text-text'
                  }`}
                >
                  {tab === 'setup' ? 'Setup guide' : 'Status'}
                </button>
              ))}
            </div>

            {activeTab === 'setup' ? (
              <div className="mt-5">
                <div
                  role="tablist"
                  aria-label="Phone setup method"
                  className="grid grid-cols-2 rounded-lg border border-border/80 bg-bg/35 p-1"
                >
                  {([
                    ['macrodroid', 'MacroDroid'],
                    ['relay', 'PushPush Relay'],
                  ] as const).map(([method, label]) => (
                    <button
                      key={method}
                      id={`phone-setup-${method}-tab`}
                      type="button"
                      role="tab"
                      aria-selected={setupMethod === method}
                      aria-controls={`phone-setup-${method}-panel`}
                      onClick={() => setSetupMethod(method)}
                      className={`rounded-md px-3 py-2 text-[0.64rem] font-semibold transition ${
                        setupMethod === method
                          ? 'bg-surface text-blue shadow-sm ring-1 ring-blue/15'
                          : 'text-muted hover:text-text'
                      }`}
                    >
                      {label}
                    </button>
                  ))}
                </div>

                {setupMethod === 'macrodroid' ? (
                  <div
                    id="phone-setup-macrodroid-panel"
                    role="tabpanel"
                    aria-labelledby="phone-setup-macrodroid-tab"
                    className="mt-5 grid gap-5 lg:grid-cols-[minmax(0,1fr)_17rem] lg:items-start"
                  >
                    <div className="min-w-0">
                      <div className="border-b border-border">
                        <p className="text-[0.58rem] font-semibold uppercase tracking-[0.14em] text-blue">MacroDroid setup</p>
                        <p className="mt-0.5 text-[0.68rem] text-muted">Create notification and heartbeat macros manually.</p>
                      </div>
                      <SetupGuide
                        setup={setup}
                        secrets={secrets}
                        busy={busy}
                        onReveal={() => void reveal()}
                      />
                    </div>

                    <aside className="w-full rounded-xl border border-blue/20 bg-blue/5 p-3">
                      <div className="grid gap-3">
                        <div className="overflow-hidden rounded-lg border border-white/80 bg-white p-2 shadow-sm">
                          <LocalQrCode
                            value={qrPayload}
                            size={256}
                            alt="Non-secret combined phone monitoring setup reference QR code"
                            fallback="Use the connection details below instead."
                            className="mx-auto aspect-square w-full"
                          />
                        </div>
                        <div className="min-w-0">
                          <div className="flex flex-wrap items-center gap-2">
                            <p className="text-[0.64rem] font-semibold text-text">MacroDroid setup reference</p>
                            <span className="rounded bg-blue/10 px-1.5 py-0.5 text-[0.46rem] font-semibold uppercase tracking-wider text-blue">Guide QR</span>
                          </div>
                          <p className="mt-1.5 text-[0.55rem] leading-relaxed text-muted">
                            Scanning opens a plain-text guide with the live callback URLs, HTTP settings, Magic Text and heartbeat interval.
                          </p>
                          <p className="mt-2 text-[0.52rem] font-medium text-blue">No credentials are stored in this code.</p>
                        </div>
                      </div>
                    </aside>
                  </div>
                ) : (
                  <div
                    id="phone-setup-relay-panel"
                    role="tabpanel"
                    aria-labelledby="phone-setup-relay-tab"
                    className="mt-5 grid gap-5 lg:grid-cols-[minmax(0,1fr)_17rem] lg:items-start"
                  >
                    <div className="min-w-0">
                      <div className="border-b border-border">
                        <p className="text-[0.58rem] font-semibold uppercase tracking-[0.14em] text-blue">PushPush Relay setup</p>
                        <p className="mt-0.5 text-[0.68rem] text-muted">Pair the dedicated Android app in one scan.</p>
                      </div>
                      <ol className="mt-4">
                        <Step number={1} title="Install and open PushPush Relay">
                          Install the relay app on the payment phone, open it and choose the QR pairing flow.
                        </Step>
                        <Step number={2} title="Reveal and scan the pairing QR">
                          The QR contains this deployment&apos;s callback URLs, shared secret, and the linked+active payment methods. Reveal it only while the phone is ready to scan.
                        </Step>
                        <Step number={3} title="Grant notification access">
                          Allow the app to read notifications from the banking apps you select, run in the background and ignore battery optimisation.
                        </Step>
                        <Step number={4} title="Confirm the phone comes online">
                          The app starts sending heartbeats after pairing. The connection status above updates after the first successful heartbeat.
                        </Step>
                      </ol>
                    </div>

                    <aside className="w-full rounded-xl border border-blue/25 bg-blue/5 p-3">
                      {pairingQrPayload ? (
                        <div className="grid gap-3">
                          <div className="overflow-hidden rounded-lg border border-white/80 bg-white p-2 shadow-sm">
                            <LocalQrCode
                              value={pairingQrPayload}
                              size={256}
                              alt="PushPush Relay app pairing QR code"
                              fallback="Use the connection details below instead."
                              className="mx-auto aspect-square w-full"
                            />
                          </div>
                          <div>
                            <div className="flex flex-wrap items-center gap-2">
                              <p className="text-[0.64rem] font-semibold text-text">Ready to scan</p>
                              <span className="rounded bg-red/10 px-1.5 py-0.5 text-[0.46rem] font-semibold uppercase tracking-wider text-red">Secret inside</span>
                            </div>
                            <p className="mt-1.5 text-[0.55rem] leading-relaxed text-muted">
                              Scan this code with PushPush Relay. Do not share or save it.
                            </p>
                            <button
                              type="button"
                              onClick={() => setSecrets(null)}
                              className="mt-3 w-full rounded-md border border-red/25 bg-red/5 px-2.5 py-1.5 text-[0.6rem] font-semibold text-red transition hover:bg-red/10"
                            >
                              Hide pairing QR
                            </button>
                          </div>
                        </div>
                      ) : (
                        <div className="grid min-h-64 place-items-center text-center">
                          <div>
                            <span className="mx-auto flex size-10 items-center justify-center rounded-full border border-blue/25 bg-surface text-lg text-blue" aria-hidden="true">⌁</span>
                            <p className="mt-3 text-[0.68rem] font-semibold text-text">Pairing QR hidden</p>
                            <p className="mt-1.5 text-[0.55rem] leading-relaxed text-muted">
                              Reveal it when the relay app is open and ready to scan.
                            </p>
                            <button
                              type="button"
                              disabled={busy || !setup.notify_credential_configured}
                              onClick={() => void reveal()}
                              className="mt-3 rounded-md bg-blue px-3 py-1.5 text-[0.62rem] font-semibold text-white shadow-sm transition hover:brightness-110 disabled:opacity-50"
                            >
                              {busy ? 'Revealing…' : 'Reveal pairing QR'}
                            </button>
                            {!setup.notify_credential_configured ? (
                              <p className="mt-2 text-[0.52rem] text-amber-600">Configure the shared callback secret first.</p>
                            ) : null}
                          </div>
                        </div>
                      )}
                    </aside>
                  </div>
                )}
              </div>
            ) : (
              <div className="mt-4">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div>
                    <p className="text-[0.58rem] font-semibold uppercase tracking-[0.14em] text-blue">Callback history</p>
                    <p className="mt-0.5 text-[0.68rem] text-muted">Accepted, blocked, and malformed phone callback attempts.</p>
                  </div>
                  <div className="flex flex-wrap items-center gap-2">
                    <div className="flex rounded-md border border-border/80 bg-bg/35 p-0.5" aria-label="Filter callback history">
                      {([
                        ['all', 'Both'],
                        ['heartbeat', 'Heartbeats'],
                        ['payment', 'Payments'],
                      ] as const).map(([filter, label]) => (
                        <button
                          key={filter}
                          type="button"
                          aria-pressed={callbackHistoryFilter === filter}
                          onClick={() => setCallbackHistoryFilter(filter)}
                          className={`rounded px-2 py-1 text-[0.55rem] font-medium transition ${
                            callbackHistoryFilter === filter
                              ? 'bg-blue text-white shadow-sm'
                              : 'text-muted hover:text-text'
                          }`}
                        >
                          {label}
                        </button>
                      ))}
                    </div>
                    <span className="text-[0.58rem] text-muted">Latest 50 requests</span>
                  </div>
                </div>
                {setup.callback_history_error ? (
                  <p className="mt-3 rounded-lg border border-amber-500/25 bg-amber-500/5 px-3 py-2 text-[0.63rem] text-amber-600">
                    {setup.callback_history_error}
                  </p>
                ) : setup.callback_history.length === 0 ? (
                  <p className="mt-3 rounded-lg border border-border/80 bg-bg/35 px-3 py-5 text-center text-[0.65rem] text-muted">
                    No callback attempts have been recorded yet. Run the heartbeat macro once from the physical phone.
                  </p>
                ) : filteredCallbackHistory.length === 0 ? (
                  <p className="mt-3 rounded-lg border border-border/80 bg-bg/35 px-3 py-5 text-center text-[0.65rem] text-muted">
                    No {callbackHistoryFilter === 'heartbeat' ? 'heartbeat' : 'payment'} callback attempts are in the latest 50 requests.
                  </p>
                ) : (
                  <div className="mt-3 overflow-hidden rounded-lg border border-border/80">
                    <div className="max-h-96 divide-y divide-border/70 overflow-y-auto">
                      {filteredCallbackHistory.map((attempt, index) => {
                        const blocked = attempt.outcome === 'blocked';
                        const accepted = attempt.outcome === 'accepted';
                        const label = attempt.endpoint === 'notify' ? 'Payment notification' : 'Phone heartbeat';
                        const actor = attempt.device_id || attempt.app || attempt.detail || 'No device or app label';
                        return (
                          <div key={`${attempt.received_at}-${attempt.endpoint}-${index}`} className="grid gap-1.5 px-3 py-2.5 sm:grid-cols-[1fr_auto] sm:items-center">
                            <div className="min-w-0">
                              <div className="flex flex-wrap items-center gap-2">
                                <span className="text-[0.64rem] font-medium text-text">{label}</span>
                                <span className={`rounded px-1.5 py-0.5 text-[0.5rem] font-semibold uppercase tracking-wide ${
                                  accepted ? 'bg-green/10 text-green' : blocked ? 'bg-red/10 text-red' : 'bg-amber-500/10 text-amber-600'
                                }`}>{attempt.outcome}</span>
                                <span className="text-[0.55rem] text-muted">HTTP {attempt.status_code}</span>
                              </div>
                              <p className="mt-0.5 truncate text-[0.58rem] text-muted">{actor}</p>
                            </div>
                            <time className="text-[0.56rem] text-muted" dateTime={attempt.received_at}>
                              {new Date(attempt.received_at).toLocaleString()}
                            </time>
                          </div>
                        );
                      })}
                    </div>
                  </div>
                )}
              </div>
            )}

            <details className="group mt-5 rounded-lg border border-border/80 bg-bg/35">
              <summary className="flex cursor-pointer list-none items-center justify-between gap-3 px-3 py-2.5 text-[0.68rem] font-medium text-text">
                <span>
                  Connection details
                  <span className="ml-2 font-normal text-muted">Credentials, headers and payload templates</span>
                </span>
                <span className="text-muted transition group-open:rotate-180">⌄</span>
              </summary>
              <div className="border-t border-border px-3 pb-3">
                <div className="flex flex-wrap items-center justify-between gap-2 py-2.5">
                  <p className="text-[0.62rem] text-muted">
                    Secrets are deployment-managed and shown only after an explicit reveal.
                  </p>
                  {!secrets ? (
                    <button
                      type="button"
                      disabled={busy}
                      onClick={() => void reveal()}
                      className="rounded-md bg-blue px-2.5 py-1.5 text-[0.62rem] font-semibold text-white shadow-sm transition hover:brightness-110 disabled:opacity-50"
                    >
                      Reveal credentials
                    </button>
                  ) : null}
                </div>
                <div className="rounded-lg border border-border/70 bg-surface px-3">
                  <SecretRow
                    label="Shared callback secret"
                    configured={setup.notify_credential_configured}
                    value={secrets?.shared_secret}
                  />
                </div>
                <div className="mt-3 rounded-lg border border-border/70 bg-surface px-3">
                  <TechnicalRow label="Method" value="POST" />
                  <TechnicalRow label="Header" value="X-Webhook-Secret" />
                  <TechnicalRow label="Event ID Header" value={`X-Event-ID: ${notificationEventId}`} />
                  <TechnicalRow label="Notification JSON" value={notifyBody} />
                  <TechnicalRow label="Heartbeat JSON" value={heartbeatBody} />
                </div>
              </div>
            </details>
          </>
        )}
      </div>
    </section>
  );
}
