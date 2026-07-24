package bark

import (
	"bytes"
	"context"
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
	pushURL      = "https://api.day.app/push"
	deviceURLFmt = "https://api.day.app/%s"
	ivAlphabet   = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
)

// Client sends push notifications via Bark, with optional encryption.
type Client struct {
	deviceKey string
	enc       *encryption
	httpCli   *http.Client
}

// encryption holds the parsed encryption configuration.
type encryption struct {
	block  cipher.Block
	mode   string // CBC, ECB, GCM
	ivSize int
}

// PushParams holds all configurable parameters for a Bark push.
type PushParams struct {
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

// barkResponse is the JSON response from the Bark API.
type barkResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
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
func (c *Client) Push(p PushParams) error {
	return c.PushContext(context.Background(), p)
}

// PushContext sends a push notification via Bark and supports cancellation.
func (c *Client) PushContext(ctx context.Context, p PushParams) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.enc != nil {
		return c.pushEncrypted(ctx, p)
	}
	return c.pushPlain(ctx, p)
}

// pushPlain sends an unencrypted JSON POST to /push.
func (c *Client) pushPlain(ctx context.Context, p PushParams) error {
	payload := map[string]interface{}{
		"device_key": c.deviceKey,
		"title":      p.Title,
		"subtitle":   p.Subtitle,
		"body":       p.Body,
		"icon":       p.Icon,
		"url":        p.URL,
		"group":      p.Group,
		"sound":      p.Sound,
		"level":      p.Level,
		"badge":      p.Badge,
		"isArchive":  p.IsArchive,
		"autoCopy":   p.AutoCopy,
		"copy":       p.Copy,
	}
	jsonBody, _ := json.Marshal(payload)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, pushURL, bytes.NewReader(jsonBody))
	if err != nil {
		return fmt.Errorf("bark: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := c.httpCli.Do(req)
	if err != nil {
		return fmt.Errorf("bark: send request: %w", err)
	}
	defer resp.Body.Close()

	return checkBarkResponse(resp)
}

// pushEncrypted encrypts the JSON payload and sends it via form-encoded POST to /{deviceKey}.
func (c *Client) pushEncrypted(ctx context.Context, p PushParams) error {
	payload := map[string]interface{}{
		"title":     p.Title,
		"subtitle":  p.Subtitle,
		"body":      p.Body,
		"icon":      p.Icon,
		"url":       p.URL,
		"group":     p.Group,
		"sound":     p.Sound,
		"level":     p.Level,
		"badge":     p.Badge,
		"isArchive": p.IsArchive,
		"autoCopy":  p.AutoCopy,
		"copy":      p.Copy,
	}
	jsonBody, _ := json.Marshal(payload)

	iv, err := c.enc.newIV()
	if err != nil {
		return fmt.Errorf("bark: generate IV: %w", err)
	}

	ciphertext, err := c.enc.encrypt(jsonBody, iv)
	if err != nil {
		return fmt.Errorf("bark: encrypt: %w", err)
	}

	// Ciphertext must be base64-encoded; IV is sent as raw string (URL-encoded by form).
	encoded := base64.StdEncoding.EncodeToString(ciphertext)
	ivStr := string(iv)

	form := url.Values{}
	form.Set("ciphertext", encoded)
	form.Set("iv", ivStr)

	deviceURL := fmt.Sprintf(deviceURLFmt, c.deviceKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, deviceURL, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("bark: create encrypted request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")

	resp, err := c.httpCli.Do(req)
	if err != nil {
		return fmt.Errorf("bark: send encrypted request: %w", err)
	}
	defer resp.Body.Close()

	return checkBarkResponse(resp)
}

func (e *encryption) newIV() ([]byte, error) {
	iv := make([]byte, e.ivSize)
	const maxUnbiasedByte = 256 - (256 % len(ivAlphabet))
	randomBytes := make([]byte, e.ivSize*2)

	for index := 0; index < len(iv); {
		if _, err := rand.Read(randomBytes); err != nil {
			return nil, err
		}
		for _, randomByte := range randomBytes {
			if int(randomByte) >= maxUnbiasedByte {
				continue
			}
			iv[index] = ivAlphabet[int(randomByte)%len(ivAlphabet)]
			index++
			if index == len(iv) {
				break
			}
		}
	}
	return iv, nil
}

// checkBarkResponse validates the Bark API HTTP response and JSON body.
func checkBarkResponse(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bark: HTTP %d: %s", resp.StatusCode, string(body))
	}

	var br barkResponse
	if err := json.Unmarshal(body, &br); err != nil {
		return fmt.Errorf("bark: parse response: %w", err)
	}
	if br.Code != 200 {
		return fmt.Errorf("bark: API error code=%d: %s", br.Code, br.Message)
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

	var ivSize int
	switch mode {
	case "CBC", "ECB":
		ivSize = 16
	case "GCM":
		ivSize = 12
	default:
		return nil, fmt.Errorf("unsupported mode: %s (use CBC/ECB/GCM)", cfg.Mode)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create AES cipher: %w", err)
	}

	return &encryption{
		block:  block,
		mode:   mode,
		ivSize: ivSize,
	}, nil
}

// ---------------------------------------------------------------------------
// AES encryption modes
// ---------------------------------------------------------------------------

func encryptCBC(block cipher.Block, plaintext, iv []byte) ([]byte, error) {
	padded := pkcs7Pad(plaintext, aes.BlockSize)
	ciphertext := make([]byte, len(padded))
	mode := cipher.NewCBCEncrypter(block, iv)
	mode.CryptBlocks(ciphertext, padded)
	return ciphertext, nil
}

func encryptECB(block cipher.Block, plaintext []byte) ([]byte, error) {
	padded := pkcs7Pad(plaintext, aes.BlockSize)
	ciphertext := make([]byte, len(padded))
	for i := 0; i < len(padded); i += aes.BlockSize {
		block.Encrypt(ciphertext[i:i+aes.BlockSize], padded[i:i+aes.BlockSize])
	}
	return ciphertext, nil
}

func encryptGCM(block cipher.Block, plaintext, iv []byte) ([]byte, error) {
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	copy(nonce, iv)
	// GCM.Seal returns: ciphertext || auth-tag (combined)
	return gcm.Seal(nil, nonce, plaintext, nil), nil
}

// ---------------------------------------------------------------------------
// PKCS7 padding
// ---------------------------------------------------------------------------

func pkcs7Pad(data []byte, blockSize int) []byte {
	padLen := blockSize - (len(data) % blockSize)
	padding := bytes.Repeat([]byte{byte(padLen)}, padLen)
	return append(data, padding...)
}
