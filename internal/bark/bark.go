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
	"strings"
	"time"

	"barks/internal/config"
)

const (
	pushURL             = "https://api.day.app/push"
	ivAlphabet          = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	maxPushAttempts     = 3
	maxResponseBodySize = 1 << 20
)

// Client sends push notifications via Bark, with optional encryption.
type Client struct {
	deviceKeys    []string
	isArchive     bool
	enc           *encryption
	httpCli       *http.Client
	retryBaseWait time.Duration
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
	Code    int                  `json:"code"`
	Message string               `json:"message"`
	Data    []barkDeviceResponse `json:"data"`
}

type barkDeviceResponse struct {
	Code      int    `json:"code"`
	Message   string `json:"message"`
	DeviceKey string `json:"device_key"`
}

type pushRequest struct {
	DeviceKey  string   `json:"device_key,omitempty"`
	DeviceKeys []string `json:"device_keys,omitempty"`
	PushParams
	Ciphertext string `json:"ciphertext,omitempty"`
	IV         string `json:"iv,omitempty"`
}

// NewClient creates a new Bark push client.
func NewClient(cfg config.BarkConfig) (*Client, error) {
	if cfg.Key != "" && len(cfg.DeviceKeys) > 0 {
		return nil, fmt.Errorf("bark: key and device_keys cannot both be set")
	}
	deviceKeys := append([]string(nil), cfg.DeviceKeys...)
	if len(deviceKeys) == 0 && cfg.Key != "" {
		deviceKeys = []string{cfg.Key}
	}
	if len(deviceKeys) == 0 {
		return nil, fmt.Errorf("bark: no device keys configured")
	}

	c := &Client{
		deviceKeys:    deviceKeys,
		isArchive:     cfg.IsArchive,
		retryBaseWait: time.Second,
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
	if p.IsArchive == "" && c.isArchive {
		p.IsArchive = "1"
	}

	// Prepare once so target-specific retries resend the same encrypted message.
	// A later source delivery calls PushContext again and receives a fresh IV.
	request, err := c.prepareRequest(p)
	if err != nil {
		return err
	}

	pending := append([]string(nil), c.deviceKeys...)
	var lastErr error
	for attempt := 0; attempt < maxPushAttempts; attempt++ {
		if attempt > 0 {
			if err := c.waitBeforeRetry(ctx, attempt); err != nil {
				return err
			}
		}

		failed, err := c.sendRequest(ctx, request, pending)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if len(failed) > 0 {
			pending = failed
		}
		lastErr = err
	}

	return fmt.Errorf("bark: push failed after %d attempts with %d of %d targets pending: %w",
		maxPushAttempts, len(pending), len(c.deviceKeys), lastErr)
}

func (c *Client) prepareRequest(p PushParams) (pushRequest, error) {
	if c.enc == nil {
		return pushRequest{PushParams: p}, nil
	}

	jsonBody, err := json.Marshal(p)
	if err != nil {
		return pushRequest{}, fmt.Errorf("bark: encode encrypted payload: %w", err)
	}
	iv, err := c.enc.newIV()
	if err != nil {
		return pushRequest{}, fmt.Errorf("bark: generate IV: %w", err)
	}
	ciphertext, err := c.enc.encrypt(jsonBody, iv)
	if err != nil {
		return pushRequest{}, fmt.Errorf("bark: encrypt: %w", err)
	}

	return pushRequest{
		Ciphertext: base64.StdEncoding.EncodeToString(ciphertext),
		IV:         string(iv),
	}, nil
}

func (c *Client) sendRequest(ctx context.Context, base pushRequest, targets []string) ([]string, error) {
	requestBody := base
	if len(targets) == 1 {
		requestBody.DeviceKey = targets[0]
	} else {
		requestBody.DeviceKeys = append([]string(nil), targets...)
	}

	jsonBody, err := json.Marshal(requestBody)
	if err != nil {
		return nil, fmt.Errorf("bark: encode request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, pushURL, bytes.NewReader(jsonBody))
	if err != nil {
		return nil, fmt.Errorf("bark: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := c.httpCli.Do(req)
	if err != nil {
		return nil, fmt.Errorf("bark: send request: %w", err)
	}
	defer resp.Body.Close()

	return checkBarkResponse(resp, targets)
}

func (c *Client) waitBeforeRetry(ctx context.Context, attempt int) error {
	delay := time.Duration(attempt) * c.retryBaseWait
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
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

// checkBarkResponse validates both the top-level API result and batch device results.
func checkBarkResponse(resp *http.Response, targets []string) ([]string, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize+1))
	if err != nil {
		return nil, fmt.Errorf("bark: read response: %w", err)
	}
	if len(body) > maxResponseBodySize {
		return nil, fmt.Errorf("bark: response exceeds %d bytes", maxResponseBodySize)
	}

	var br barkResponse
	parseErr := json.Unmarshal(body, &br)
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		if parseErr == nil && br.Message != "" {
			return nil, fmt.Errorf("bark: HTTP %d: %s", resp.StatusCode, br.Message)
		}
		return nil, fmt.Errorf("bark: HTTP %d", resp.StatusCode)
	}
	if parseErr != nil {
		return nil, fmt.Errorf("bark: parse response: %w", parseErr)
	}
	if br.Code != 200 {
		return nil, fmt.Errorf("bark: API error code=%d: %s", br.Code, br.Message)
	}
	if len(targets) <= 1 {
		return nil, nil
	}
	if len(br.Data) != len(targets) {
		return nil, fmt.Errorf("bark: batch response contains %d results for %d targets", len(br.Data), len(targets))
	}

	results := make(map[string]barkDeviceResponse, len(br.Data))
	expected := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		expected[target] = struct{}{}
	}
	for _, result := range br.Data {
		if _, ok := expected[result.DeviceKey]; !ok {
			return nil, fmt.Errorf("bark: batch response contains an unknown target")
		}
		if _, duplicate := results[result.DeviceKey]; duplicate {
			return nil, fmt.Errorf("bark: batch response contains a duplicate target")
		}
		results[result.DeviceKey] = result
	}

	failed := make([]string, 0)
	for _, target := range targets {
		result, ok := results[target]
		if !ok {
			return nil, fmt.Errorf("bark: batch response is missing a target")
		}
		if result.Code != 200 {
			failed = append(failed, target)
		}
	}
	if len(failed) > 0 {
		return failed, fmt.Errorf("bark: %d of %d device pushes failed", len(failed), len(targets))
	}
	return nil, nil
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
