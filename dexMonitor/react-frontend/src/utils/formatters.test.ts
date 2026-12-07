import { describe, expect, it } from 'vitest';
import { formatDateTimeLabel } from './formatters';

describe('formatDateTimeLabel', () => {
  it('formats as compact dd.mm.yy HH:MM in the given timezone', () => {
    expect(formatDateTimeLabel('2026-12-20T14:05:00Z', 'UTC')).toBe('20.12.26 14:05');
    expect(formatDateTimeLabel('2026-12-20T14:05:00Z', 'Europe/Berlin')).toBe('20.12.26 15:05');
  });

  it('uses 00 for midnight and zero-pads day and month', () => {
    expect(formatDateTimeLabel('2026-03-04T00:07:00Z', 'UTC')).toBe('04.03.26 00:07');
  });

  it('returns a dash for unparseable input', () => {
    expect(formatDateTimeLabel('', 'UTC')).toBe('—');
  });
});
