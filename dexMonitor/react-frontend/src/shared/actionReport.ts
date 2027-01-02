import { errorMessage } from '../api/client';
import type { useAction } from './queryClient';

/** What the operator reads after an action. */
export type Report = { error?: string; notice?: string };

/** Runs an operator action and reports its outcome; `work` returns the success notice. */
export function perform(action: Pick<ReturnType<typeof useAction>, 'run'>, report: (report: Report) => void, work: () => Promise<string>, key?: string) {
  action.run(async () => {
    report({});
    try {
      report({ notice: await work() });
    } catch (error) {
      report({ error: errorMessage(error) });
    }
  }, key);
}
