import { act, cleanup, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { render } from '../test/render';
import { AuthProvider } from './AuthContext';
import { useAuth } from '../hooks/useAuth';
import { authLogout, authMe, authRegistrationAvailable } from '../api/auth';
import { clearEditionMeta, setPublicEditionMeta } from '../test/edition';

vi.mock('../api/auth', () => ({
  authMe: vi.fn(),
  authLogin: vi.fn(),
  authLogout: vi.fn(),
  authRegister: vi.fn(),
  authRegistrationAvailable: vi.fn().mockResolvedValue({ available: false }),
}));

const mockedMe = vi.mocked(authMe);

function Status() {
  const { status, logout } = useAuth();
  return <button data-testid="status" onClick={() => void logout().catch(() => {})}>{status}</button>;
}

async function renderAuthed() {
  mockedMe.mockResolvedValueOnce({ username: 'alice' });
  const { queryClient } = render(<AuthProvider><Status /></AuthProvider>);
  await waitFor(() => expect(screen.getByTestId('status').textContent).toBe('authed'));
  queryClient.setQueryDefaults(['trading-accounts'], { gcTime: Infinity });
  queryClient.setQueryData(['trading-accounts'], [{ id: 1 }]);
  return queryClient;
}

describe('AuthProvider auth:unauthorized handling', () => {
  beforeEach(() => {
    mockedMe.mockReset();
    vi.spyOn(console, 'warn').mockImplementation(() => {});
  });
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('stays signed in when a stray 401 arrives but the session is still valid', async () => {
    const queryClient = await renderAuthed();
    mockedMe.mockResolvedValue({ username: 'alice' });

    await act(async () => {
      window.dispatchEvent(new Event('auth:unauthorized'));
      window.dispatchEvent(new Event('auth:unauthorized'));
    });

    await waitFor(() => expect(mockedMe).toHaveBeenCalledTimes(2));
    expect(screen.getByTestId('status').textContent).toBe('authed');
    expect(queryClient.getQueryData(['trading-accounts'])).toBeTruthy();
  });

  it('drops to the login page and forgets cached data when the session is really gone', async () => {
    const queryClient = await renderAuthed();
    mockedMe.mockRejectedValue(new Error('unauthorized'));

    await act(async () => {
      window.dispatchEvent(new Event('auth:unauthorized'));
    });

    await waitFor(() => expect(screen.getByTestId('status').textContent).toBe('anon'));
    expect(queryClient.getQueryCache().getAll()).toHaveLength(0);
  });

  it('forgets cached data on logout, even when the logout request fails', async () => {
    const queryClient = await renderAuthed();
    vi.mocked(authLogout).mockRejectedValueOnce(new Error('offline'));
    act(() => screen.getByTestId('status').click());

    await waitFor(() => expect(screen.getByTestId('status').textContent).toBe('anon'));
    expect(queryClient.getQueryCache().getAll()).toHaveLength(0);
  });
});

describe('AuthProvider in the public monitor edition', () => {
  beforeEach(() => {
    mockedMe.mockReset();
    setPublicEditionMeta();
  });
  afterEach(() => {
    cleanup();
    clearEditionMeta();
  });

  it('skips the login check and never drops to the login page', async () => {
    render(<AuthProvider><Status /></AuthProvider>);
    expect(screen.getByTestId('status').textContent).toBe('public');

    await act(async () => {
      window.dispatchEvent(new Event('auth:unauthorized'));
    });

    expect(screen.getByTestId('status').textContent).toBe('public');
    expect(mockedMe).not.toHaveBeenCalled();
    expect(vi.mocked(authRegistrationAvailable)).not.toHaveBeenCalled();
  });
});
