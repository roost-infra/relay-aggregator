package store

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func testKey() []byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	return key
}

func TestAESRoundTrip(t *testing.T) {
	c, err := NewAESCipher(testKey())
	if err != nil {
		t.Fatalf("NewAESCipher: %v", err)
	}
	plaintexts := [][]byte{
		{},
		[]byte("hello"),
		[]byte("你好，世界 — üñïçødé"),
		bytes.Repeat([]byte("long message "), 4096),
	}
	for _, pt := range plaintexts {
		ct, err := c.Encrypt(pt)
		if err != nil {
			t.Fatalf("Encrypt(%d bytes): %v", len(pt), err)
		}
		if bytes.Contains(ct, pt) && len(pt) > 8 {
			t.Fatalf("ciphertext contains the plaintext")
		}
		got, err := c.Decrypt(ct)
		if err != nil {
			t.Fatalf("Decrypt: %v", err)
		}
		if !bytes.Equal(got, pt) {
			t.Fatalf("round trip mismatch: got %q want %q", got, pt)
		}
	}
}

func TestAESNonceIsFresh(t *testing.T) {
	c, _ := NewAESCipher(testKey())
	a, err := c.Encrypt([]byte("same"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Encrypt([]byte("same"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a, b) {
		t.Fatal("two encryptions produced identical envelopes (nonce reuse)")
	}
	if len(a) != 1+12+len("same")+16 {
		t.Fatalf("envelope length = %d", len(a))
	}
}

func TestAESRejectsTampering(t *testing.T) {
	c, _ := NewAESCipher(testKey())
	ct, _ := c.Encrypt([]byte("secret"))
	cases := map[string][]byte{
		"empty":       {},
		"short":       {cipherVersion, 1, 2},
		"bad version": append([]byte{cipherVersion + 1}, ct[1:]...),
		"flipped tag": func() []byte {
			out := append([]byte(nil), ct...)
			out[len(out)-1] ^= 0xff
			return out
		}(),
		"flipped nonce": func() []byte {
			out := append([]byte(nil), ct...)
			out[1] ^= 0xff
			return out
		}(),
	}
	for name, blob := range cases {
		if _, err := c.Decrypt(blob); !errors.Is(err, ErrCiphertext) {
			t.Errorf("%s: error = %v, want ErrCiphertext", name, err)
		}
	}
}

func TestAESWrongKey(t *testing.T) {
	a, _ := NewAESCipher(testKey())
	b, _ := NewAESCipher(bytes.Repeat([]byte{0xaa}, 32))
	ct, _ := a.Encrypt([]byte("secret"))
	if _, err := b.Decrypt(ct); !errors.Is(err, ErrCiphertext) {
		t.Fatalf("error = %v, want ErrCiphertext", err)
	}
}

func TestAESKeyValidation(t *testing.T) {
	for _, n := range []int{0, 1, 16, 31, 33, 64} {
		if _, err := NewAESCipher(make([]byte, n)); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("key length %d: error = %v, want ErrInvalidKey", n, err)
		}
	}
	if _, err := NewAESCipherFromBase64("not base64!!!"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("bad base64 error = %v", err)
	}
	short := base64.StdEncoding.EncodeToString(make([]byte, 16))
	if _, err := NewAESCipherFromBase64(short); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("short key error = %v", err)
	}
}

func TestCipherFromEnv(t *testing.T) {
	key := testKey()
	encoded := base64.StdEncoding.EncodeToString(key)

	t.Run("missing", func(t *testing.T) {
		_, err := cipherFromEnv(func(string) string { return "" })
		if !errors.Is(err, ErrMissingKey) {
			t.Fatalf("error = %v, want ErrMissingKey", err)
		}
		_, err = cipherFromEnv(func(string) string { return "   " })
		if !errors.Is(err, ErrMissingKey) {
			t.Fatalf("blank error = %v, want ErrMissingKey", err)
		}
	})

	t.Run("valid", func(t *testing.T) {
		c, err := cipherFromEnv(func(name string) string {
			if name != EnvContextStoreKey {
				t.Fatalf("looked up %q", name)
			}
			return "  " + encoded + "  "
		})
		if err != nil {
			t.Fatalf("cipherFromEnv: %v", err)
		}
		ct, err := c.Encrypt([]byte("hi"))
		if err != nil {
			t.Fatal(err)
		}
		pt, err := c.Decrypt(ct)
		if err != nil || string(pt) != "hi" {
			t.Fatalf("round trip = %q, %v", pt, err)
		}
	})

	t.Run("invalid", func(t *testing.T) {
		_, err := cipherFromEnv(func(string) string { return encoded + "AAAA" })
		if !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("error = %v, want ErrInvalidKey", err)
		}
	})

	t.Run("no key material in error", func(t *testing.T) {
		_, err := cipherFromEnv(func(string) string { return "not-base64-secret" })
		if err == nil {
			t.Fatal("expected an error")
		}
		if strings.Contains(err.Error(), "not-base64-secret") {
			t.Fatalf("error leaks the key value: %v", err)
		}
	})
}

func TestNoopCipher(t *testing.T) {
	c := NoopCipher{}
	pt := []byte("plain")
	ct, err := c.Encrypt(pt)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ct, pt) {
		t.Fatalf("NoopCipher.Encrypt = %q, want identity", ct)
	}
	// The result must not alias the caller's buffer.
	ct[0] = 'P'
	if pt[0] != 'p' {
		t.Fatal("NoopCipher aliased the plaintext")
	}
	got, err := c.Decrypt([]byte("plain"))
	if err != nil || string(got) != "plain" {
		t.Fatalf("Decrypt = %q, %v", got, err)
	}
	empty, err := c.Encrypt(nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("nil encrypt = %v, %v", empty, err)
	}
}
