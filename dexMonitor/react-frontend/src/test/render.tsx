import type { ReactNode } from 'react';
import { vi } from 'vitest';
import { QueryClientProvider } from '@tanstack/react-query';
import { render as baseRender, renderHook as baseRenderHook } from '@testing-library/react';
import { createQueryClient } from '../shared/queryClient';

/** A fresh cache per render, with the same defaults as the app. */
function withQueryClient() {
  const queryClient = createQueryClient();
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  return { queryClient, wrapper };
}

export function render(ui: ReactNode) {
  const { queryClient, wrapper } = withQueryClient();
  return { queryClient, ...baseRender(ui, { wrapper }) };
}

export function renderHook<Result, Props>(callback: (props: Props) => Result, initialProps?: Props) {
  const { queryClient, wrapper } = withQueryClient();
  return { queryClient, ...baseRenderHook(callback, { wrapper, initialProps }) };
}

/** jsdom matches no media query, which is the narrow layout. This matches all of them. */
export function stubWideScreen() {
  vi.spyOn(window, 'matchMedia').mockReturnValue({ matches: true, addEventListener: vi.fn(), removeEventListener: vi.fn() } as unknown as MediaQueryList);
}
