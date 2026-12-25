package session

import (
	"net/http"
	"testing"
	"time"
)

func TestNewManagerDefaults(t *testing.T) {
	mgr := NewManager(nil, Config{CookieSecure: true, DisableCleanup: true})
	if mgr.Lifetime != DefaultLifetime {
		t.Fatalf("Lifetime = %s, want %s", mgr.Lifetime, DefaultLifetime)
	}
	if mgr.IdleTimeout != DefaultIdleTimeout {
		t.Fatalf("IdleTimeout = %s, want %s", mgr.IdleTimeout, DefaultIdleTimeout)
	}
	if mgr.Cookie.Name != "dex_session" {
		t.Fatalf("Cookie.Name = %q, want dex_session", mgr.Cookie.Name)
	}
	if !mgr.Cookie.HttpOnly || !mgr.Cookie.Secure || mgr.Cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected cookie settings: %+v", mgr.Cookie)
	}
}

func TestNewManagerCustomLifetimes(t *testing.T) {
	mgr := NewManager(nil, Config{
		DisableCleanup: true,
		Lifetime:       12 * time.Hour,
		IdleTimeout:    2 * time.Hour,
	})
	if mgr.Lifetime != 12*time.Hour {
		t.Fatalf("Lifetime = %s, want 12h", mgr.Lifetime)
	}
	if mgr.IdleTimeout != 2*time.Hour {
		t.Fatalf("IdleTimeout = %s, want 2h", mgr.IdleTimeout)
	}
}
