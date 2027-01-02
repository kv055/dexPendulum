import { useCallback, useState } from 'react';
import * as AlertDialog from '@radix-ui/react-alert-dialog';

const buttonCls = 'rounded-md border px-3 py-1.5 text-xs font-medium transition';

/**
 * Asks before a risky action, in place of window.confirm(): `await confirm(text)`
 * is true only after a click on OK. Cancel, Escape and closing the view answer
 * no. Render `confirmDialog` anywhere in the component.
 */
export function useConfirm() {
  const [question, setQuestion] = useState<{ text: string; answer: (ok: boolean) => void } | null>(null);
  const confirm = useCallback((text: string) => new Promise<boolean>(answer => setQuestion({ text, answer })), []);
  const confirmDialog = (
    <AlertDialog.Root
      open={question !== null}
      onOpenChange={() => {
        // Runs after a click on OK too; the first answer counts.
        question?.answer(false);
        setQuestion(null);
      }}
    >
      <AlertDialog.Portal>
        <AlertDialog.Overlay className="fixed inset-0 z-[90] bg-black/60" />
        <AlertDialog.Content className="fixed left-1/2 top-1/2 z-[91] grid w-[min(26rem,calc(100vw-2rem))] -translate-x-1/2 -translate-y-1/2 gap-4 rounded-lg border border-border bg-surface p-4 text-text shadow-2xl">
          <AlertDialog.Title className="sr-only">Please confirm</AlertDialog.Title>
          <AlertDialog.Description className="whitespace-pre-line break-words text-sm leading-relaxed">{question?.text}</AlertDialog.Description>
          <div className="flex justify-end gap-2">
            <AlertDialog.Cancel className={`${buttonCls} border-border text-muted hover:text-text`}>Cancel</AlertDialog.Cancel>
            <AlertDialog.Action className={`${buttonCls} border-accent bg-accent/10 text-accent hover:bg-accent/20`} onClick={() => question?.answer(true)}>OK</AlertDialog.Action>
          </div>
        </AlertDialog.Content>
      </AlertDialog.Portal>
    </AlertDialog.Root>
  );
  return { confirm, confirmDialog };
}
