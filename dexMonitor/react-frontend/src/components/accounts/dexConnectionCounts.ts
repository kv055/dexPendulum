import type { DexConnectionMethod } from '../../api/takerControllerContract';

// connectionCounts summarizes a method's tradable venues for the row button.
export function connectionCounts(method: DexConnectionMethod | undefined) {
  const tradable = method?.venues.filter(venue => venue.status !== 'unsupported') ?? [];
  return {
    connected: tradable.filter(venue => venue.status === 'connected').length,
    total: tradable.length,
    problems: tradable.filter(venue => venue.status === 'broken').length,
  };
}
