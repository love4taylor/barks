package bark

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"barks/internal/config"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func TestPKCS7Pad(t *testing.T) {
	tests := []struct {
		name      string
		input     []byte
		blockSize int
		wantLen   int
	}{
		{"empty", []byte{}, 16, 16},
		{"one block", make([]byte, 16), 16, 32},
		{"partial", make([]byte, 10), 16, 16},
		{"exact two blocks", make([]byte, 32), 16, 48},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pkcs7Pad(tt.input, tt.blockSize)
			if len(got) != tt.wantLen {
				t.Errorf("len = %d, want %d", len(got), tt.wantLen)
			}
			if len(got)%tt.blockSize != 0 {
				t.Errorf("not aligned to block size")
			}
		})
	}
}

func TestEncryptCBCRoundTrip(t *testing.T) {
	key := make([]byte, 16)
	iv := make([]byte, 16)
	rand.Read(key)
	rand.Read(iv)

	block, _ := aes.NewCipher(key)
	plaintext := []byte("hello world from barks! 测试加密")

	encrypted, err := encryptCBC(block, plaintext, iv)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	// Decrypt to verify
	mode := cipher.NewCBCDecrypter(block, iv)
	decrypted := make([]byte, len(encrypted))
	mode.CryptBlocks(decrypted, encrypted)

	// Remove PKCS7 padding
	padLen := int(decrypted[len(decrypted)-1])
	decrypted = decrypted[:len(decrypted)-padLen]

	if !bytes.Equal(decrypted, plaintext) {
		t.Errorf("round-trip failed: got %q, want %q", decrypted, plaintext)
	}
}

func TestEncryptECBRoundTrip(t *testing.T) {
	key := make([]byte, 16)
	rand.Read(key)

	block, _ := aes.NewCipher(key)
	plaintext := []byte("hello world from barks! 测试加密")

	encrypted, err := encryptECB(block, plaintext)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	// Decrypt
	decrypted := make([]byte, len(encrypted))
	for i := 0; i < len(encrypted); i += aes.BlockSize {
		block.Decrypt(decrypted[i:i+aes.BlockSize], encrypted[i:i+aes.BlockSize])
	}
	padLen := int(decrypted[len(decrypted)-1])
	decrypted = decrypted[:len(decrypted)-padLen]

	if !bytes.Equal(decrypted, plaintext) {
		t.Errorf("round-trip failed: got %q, want %q", decrypted, plaintext)
	}
}

func TestEncryptGCMRoundTrip(t *testing.T) {
	key := make([]byte, 16)
	iv := make([]byte, 12)
	rand.Read(key)
	rand.Read(iv)

	block, _ := aes.NewCipher(key)
	plaintext := []byte(`{"body":"test","sound":"birdsong"}`)

	// Encrypt
	combined, err := encryptGCM(block, plaintext, iv)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	// Decrypt
	gcm, _ := cipher.NewGCM(block)
	decrypted, err := gcm.Open(nil, iv, combined, nil)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}

	if !bytes.Equal(decrypted, plaintext) {
		t.Errorf("round-trip failed: got %q, want %q", decrypted, plaintext)
	}
}

// TestGCMInterop verifies our GCM output matches the known Bark JS example format:
// ciphertext || auth-tag, base64-encoded.
func TestGCMInterop(t *testing.T) {
	key := []byte("1111111111111111")
	iv := []byte("111111111111")

	block, _ := aes.NewCipher(key)
	plaintext := []byte(`{"body":"test","sound":"birdsong"}`)

	combined, err := encryptGCM(block, plaintext, iv)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	encoded := base64.StdEncoding.EncodeToString(combined)
	const expected = "Jm7DoBb1BlINb9s0Kh8vRCF/Yyp9eRpIV6iRkLYxXFNgnR9Hnrkb0CFkfOsNOM0ZXMA="
	if encoded != expected {
		t.Fatalf("GCM ciphertext = %q, want %q", encoded, expected)
	}

	if len(combined) != len(plaintext)+16 {
		t.Errorf("expected %d bytes (plaintext + 16-byte tag), got %d", len(plaintext)+16, len(combined))
	}

	// Verify we can decrypt it ourselves
	gcm, _ := cipher.NewGCM(block)
	decrypted, err := gcm.Open(nil, iv, combined, nil)
	if err != nil {
		t.Fatalf("self-decrypt: %v", err)
	}
	if string(decrypted) != string(plaintext) {
		t.Errorf("self-decrypt mismatch: %q", decrypted)
	}

	t.Logf("GCM ciphertext (base64): %s", encoded)
}

func TestSetupEncryptionValidation(t *testing.T) {
	tests := []struct {
		name    string
		cfg     struct{ algo, mode, key, iv string }
		wantErr bool
	}{
		{"valid AES128+GCM without IV", struct{ algo, mode, key, iv string }{"AES128", "GCM", "1111111111111111", ""}, false},
		{"valid AES128+CBC without IV", struct{ algo, mode, key, iv string }{"AES128", "CBC", "1111111111111111", ""}, false},
		{"legacy IV ignored", struct{ algo, mode, key, iv string }{"AES128", "GCM", "1111111111111111", "legacy-static-iv"}, false},
		{"bad algorithm", struct{ algo, mode, key, iv string }{"AES999", "GCM", "1111111111111111", ""}, true},
		{"bad mode", struct{ algo, mode, key, iv string }{"AES128", "XTS", "1111111111111111", ""}, true},
		{"wrong key length", struct{ algo, mode, key, iv string }{"AES256", "GCM", "short", ""}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := setupEncryption(config.EncryptionConfig{
				Algorithm: tt.cfg.algo,
				Mode:      tt.cfg.mode,
				Key:       tt.cfg.key,
				IV:        tt.cfg.iv,
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("setupEncryption() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestEncryptionUsesRandomIVPerPush(t *testing.T) {
	tests := []struct {
		mode    string
		wantLen int
	}{
		{mode: "CBC", wantLen: 16},
		{mode: "ECB", wantLen: 16},
		{mode: "GCM", wantLen: 12},
	}

	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			enc, err := setupEncryption(config.EncryptionConfig{
				Algorithm: "AES128",
				Mode:      tt.mode,
				Key:       "1111111111111111",
				IV:        "legacy-static-iv",
			})
			if err != nil {
				t.Fatalf("setupEncryption: %v", err)
			}

			first, err := enc.newIV()
			if err != nil {
				t.Fatalf("first newIV: %v", err)
			}
			second, err := enc.newIV()
			if err != nil {
				t.Fatalf("second newIV: %v", err)
			}
			if len(first) != tt.wantLen || len(second) != tt.wantLen {
				t.Fatalf("IV lengths = [%d %d], want %d", len(first), len(second), tt.wantLen)
			}
			for _, iv := range [][]byte{first, second} {
				for _, character := range iv {
					if !strings.ContainsRune(ivAlphabet, rune(character)) {
						t.Fatalf("IV %q contains non-alphanumeric byte %q", iv, character)
					}
				}
			}
			if bytes.Equal(first, second) {
				t.Fatal("consecutive random IVs are identical")
			}
		})
	}
}

func TestPushContextHonorsCancellation(t *testing.T) {
	requestStarted := make(chan struct{})
	client := &Client{
		deviceKey: "test-device",
		httpCli: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			close(requestStarted)
			<-request.Context().Done()
			return nil, request.Context().Err()
		})},
	}

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- client.PushContext(ctx, PushParams{Body: "test"})
	}()

	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("Bark request did not start")
	}
	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("PushContext error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("PushContext did not stop after cancellation")
	}
}

func TestEncryptedPushSendsRandomRawIV(t *testing.T) {
	enc, err := setupEncryption(config.EncryptionConfig{
		Algorithm: "AES128",
		Mode:      "GCM",
		Key:       "1111111111111111",
		IV:        "legacy-static-iv",
	})
	if err != nil {
		t.Fatalf("setupEncryption: %v", err)
	}

	var ivs [][]byte
	client := &Client{
		deviceKey: "test-device",
		enc:       enc,
		httpCli: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			body, readErr := io.ReadAll(request.Body)
			if readErr != nil {
				t.Fatalf("read request body: %v", readErr)
			}
			form, parseErr := url.ParseQuery(string(body))
			if parseErr != nil {
				t.Fatalf("parse request form: %v", parseErr)
			}

			iv := []byte(form.Get("iv"))
			if len(iv) != 12 {
				t.Fatalf("raw IV length = %d, want 12", len(iv))
			}
			combined, decodeErr := base64.StdEncoding.DecodeString(form.Get("ciphertext"))
			if decodeErr != nil {
				t.Fatalf("decode ciphertext: %v", decodeErr)
			}
			gcm, gcmErr := cipher.NewGCM(enc.block)
			if gcmErr != nil {
				t.Fatalf("cipher.NewGCM: %v", gcmErr)
			}
			plaintext, decryptErr := gcm.Open(nil, iv, combined, nil)
			if decryptErr != nil {
				t.Fatalf("decrypt request: %v", decryptErr)
			}
			if !strings.Contains(string(plaintext), `"body":"test"`) {
				t.Fatalf("decrypted payload = %s, want body=test", plaintext)
			}
			ivs = append(ivs, append([]byte(nil), iv...))

			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"code":200,"message":"success"}`)),
				Header:     make(http.Header),
			}, nil
		})},
	}

	for range 2 {
		if err := client.PushContext(context.Background(), PushParams{Body: "test"}); err != nil {
			t.Fatalf("PushContext: %v", err)
		}
	}
	if bytes.Equal(ivs[0], ivs[1]) {
		t.Fatal("consecutive encrypted pushes used the same IV")
	}
}
