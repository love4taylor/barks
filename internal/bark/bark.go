package bark

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"barks/internal/config"
)

const (
	pushURL       = "https://api.day.app/push"
	deviceURLFmt  = "https://api.day.app/%s"
)

// Client sends push notifications via Bark, with optional encryption.
type Client struct {
	deviceKey string
	enc       *encryption
	httpCli   *http.Client
}

// encryption holds the parsed encryption configuration.
type encryption struct {
	block cipher.Block
	mode  string // CBC, ECB, GCM
	iv    []byte
}

// PushParams holds all configurable parameters for a Bark push.
type PushParams struct {
	DeviceKey string `json:"device_key,omitempty"`
	Title     string `json:"title,omitempty"`
	Subtitle  string `json:"subtitle,omitempty"`
	Body      string `json:"body,omitempty"`
	Icon      string `json:"icon,omitempty"`
	URL       string `json:"url,omitempty"`
	Group     string `json:"group,omitempty"`
	Sound     string `json:"sound,omitempty"`
	Level     string `json:"level,omitempty"`
	Badge     int    `json:"badge,omitempty"`
	IsArchive string `json:"isArchive,omitempty"`
	AutoCopy  string `json:"autoCopy,omitempty"`
	Copy      string `json:"copy,omitempty"`
}

// NewClient creates a new Bark push client.
func NewClient(cfg config.BarkConfig) (*Client, error) {
	c := &Client{
		deviceKey: cfg.Key,
		httpCli: &http.Client{
			Timeout: 15 * time.Second,
		},
	}

	if cfg.Encryption.Enabled {
		enc, err := setupEncryption(cfg.Encryption)
		if err != nil {
			return nil, fmt.Errorf("bark: encryption setup: %w", err)
		}
		c.enc = enc
	}

	return c, nil
}

// Push sends a push notification via Bark.
// Uses encrypted form-encoded POST when encryption is configured,
// otherwise uses JSON POST.
func (c *Client) Push(p PushParams) error {
	// Marshal params to JSON (without device_key for encrypted mode)
	jsonBody, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("bark: marshal payload: %w", err)
	}

	if c.enc != nil {
		return c.pushEncrypted(jsonBody)
	}

	// Plain mode: include device_key in JSON body, POST to /push
	p.DeviceKey = c.deviceKey
	jsonBody, _ = json.Marshal(p)

	req, err := http.NewRequest(http.MethodPost, pushURL, bytes.NewReader(jsonBody))
	if err != nil {
		return fmt.Errorf("bark: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := c.httpCli.Do(req)
	if err != nil {
		return fmt.Errorf("bark: send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("bark: HTTP %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

// pushEncrypted encrypts the JSON payload and sends it via form-encoded POST.
func (c *Client) pushEncrypted(jsonBody []byte) error {
	iv := c.enc.iv
	// If no IV configured, generate a random one
	if iv == nil {
		ivSize := 16
		if c.enc.mode == "GCM" {
			ivSize = 12
		}
		iv = make([]byte, ivSize)
		if _, err := rand.Read(iv); err != nil {
			return fmt.Errorf("bark: generate IV: %w", err)
		}
	}

	ciphertext, err := c.enc.encrypt(jsonBody, iv)
	if err != nil {
		return fmt.Errorf("bark: encrypt: %w", err)
	}

	encoded := base64.StdEncoding.EncodeToString(ciphertext)
	ivStr := string(iv)

	// Send as form-encoded POST to /{deviceKey}
	form := url.Values{}
	form.Set("ciphertext", encoded)
	form.Set("iv", ivStr)

	deviceURL := fmt.Sprintf(deviceURLFmt, c.deviceKey)
	req, err := http.NewRequest(http.MethodPost, deviceURL, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("bark: create encrypted request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")

	resp, err := c.httpCli.Do(req)
	if err != nil {
		return fmt.Errorf("bark: send encrypted request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("bark: HTTP %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

// encrypt performs AES encryption according to the configured mode.
func (e *encryption) encrypt(plaintext, iv []byte) ([]byte, error) {
	switch e.mode {
	case "CBC":
		return encryptCBC(e.block, plaintext, iv)
	case "ECB":
		return encryptECB(e.block, plaintext)
	case "GCM":
		return encryptGCM(e.block, plaintext, iv)
	default:
		return nil, fmt.Errorf("unsupported encryption mode: %s", e.mode)
	}
}

// ---------------------------------------------------------------------------
// Encryption setup
// ---------------------------------------------------------------------------

func setupEncryption(cfg config.EncryptionConfig) (*encryption, error) {
	key := []byte(cfg.Key)
	keyLen := len(key)

	// Validate key length against algorithm
	var expectedLen int
	switch strings.ToUpper(cfg.Algorithm) {
	case "AES128":
		expectedLen = 16
	case "AES192":
		expectedLen = 24
	case "AES256":
		expectedLen = 32
	default:
		return nil, fmt.Errorf("unsupported algorithm: %s (use AES128/AES192/AES256)", cfg.Algorithm)
	}
	if keyLen != expectedLen {
		return nil, fmt.Errorf("%s requires %d-byte key, got %d bytes", cfg.Algorithm, expectedLen, keyLen)
	}

	mode := strings.ToUpper(cfg.Mode)
	switch mode {
	case "CBC", "ECB":
		if len(cfg.IV) != 16 {
			return nil, fmt.Errorf("%s requires 16-byte IV, got %d bytes", mode, len(cfg.IV))
		}
	case "GCM":
		if len(cfg.IV) != 12 && len(cfg.IV) != 16 {
			return nil, fmt.Errorf("GCM requires 12-byte (recommended) or 16-byte IV, got %d bytes", len(cfg.IV))
		}
	default:
		return nil, fmt.Errorf("unsupported mode: %s (use CBC/ECB/GCM)", cfg.Mode)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create AES cipher: %w", err)
	}

	return &encryption{
		block: block,
		mode:  mode,
		iv:    []byte(cfg.IV),
	}, nil
}

// ---------------------------------------------------------------------------
// AES encryption modes
// ---------------------------------------------------------------------------

// encryptCBC encrypts with AES-CBC + PKCS7 padding.
func encryptCBC(block cipher.Block, plaintext, iv []byte) ([]byte, error) {
	padded := pkcs7Pad(plaintext, aes.BlockSize)
	ciphertext := make([]byte, len(padded))
	mode := cipher.NewCBCEncrypter(block, iv)
	mode.CryptBlocks(ciphertext, padded)
	return ciphertext, nil
}

// encryptECB encrypts with AES-ECB + PKCS7 padding.
func encryptECB(block cipher.Block, plaintext []byte) ([]byte, error) {
	padded := pkcs7Pad(plaintext, aes.BlockSize)
	ciphertext := make([]byte, len(padded))
	for i := 0; i < len(padded); i += aes.BlockSize {
		block.Encrypt(ciphertext[i:i+aes.BlockSize], padded[i:i+aes.BlockSize])
	}
	return ciphertext, nil
}

// encryptGCM encrypts with AES-GCM (no padding, appends 16-byte auth tag).
func encryptGCM(block cipher.Block, plaintext, iv []byte) ([]byte, error) {
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	// GCM.Seal appends ciphertext to nonce, then appends auth tag.
	// We want: ciphertext || tag (combined, as Bark expects).
	nonce := make([]byte, gcm.NonceSize())
	copy(nonce, iv)
	return gcm.Seal(nil, nonce, plaintext, nil), nil
}

// ---------------------------------------------------------------------------
// PKCS7 padding
// ---------------------------------------------------------------------------

// pkcs7Pad adds PKCS#7 padding to make the data length a multiple of blockSize.
func pkcs7Pad(data []byte, blockSize int) []byte {
	padLen := blockSize - (len(data) % blockSize)
	padding := bytes.Repeat([]byte{byte(padLen)}, padLen)
	return append(data, padding...)
}
