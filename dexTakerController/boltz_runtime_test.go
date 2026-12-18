package main

import "testing"

func TestPaymentHashHexConvertsLNDBase64(t *testing.T) {
	// 32 bytes 0x00..0x1f, base64 as LND REST returns it.
	b64 := "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	want := "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	if got := paymentHashHex(b64); got != want {
		t.Fatalf("got %s want %s", got, want)
	}
	if got := paymentHashHex("not base64!"); got != "not base64!" {
		t.Fatalf("unparseable hash must pass through, got %s", got)
	}
}
