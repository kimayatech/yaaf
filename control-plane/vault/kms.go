package vault

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/runtime/sigv4"
)

const envelopePrefix = "YAAFENV1:"

type encryptedEnvelope struct {
	Version    int    `json:"v"`
	Algorithm  string `json:"alg"`
	Provider   string `json:"provider"`
	KeyID      string `json:"keyId"`
	WrappedDEK string `json:"wrappedDek"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ct"`
}

func sealWithDEK(provider, keyID string, dek, wrappedDEK, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	aad := []byte(provider + ":" + keyID)
	ct := gcm.Seal(nil, nonce, plaintext, aad)
	env := encryptedEnvelope{
		Version:    1,
		Algorithm:  "AES-256-GCM",
		Provider:   provider,
		KeyID:      keyID,
		WrappedDEK: base64.StdEncoding.EncodeToString(wrappedDEK),
		Nonce:      base64.StdEncoding.EncodeToString(nonce),
		Ciphertext: base64.StdEncoding.EncodeToString(ct),
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	return append([]byte(envelopePrefix), raw...), nil
}

func parseEnvelope(data []byte) (*encryptedEnvelope, bool, error) {
	if !bytes.HasPrefix(data, []byte(envelopePrefix)) {
		return nil, false, nil
	}
	var env encryptedEnvelope
	if err := json.Unmarshal(data[len(envelopePrefix):], &env); err != nil {
		return nil, true, fmt.Errorf("invalid vault envelope: %w", err)
	}
	if env.Version != 1 {
		return nil, true, fmt.Errorf("unsupported vault envelope version %d", env.Version)
	}
	return &env, true, nil
}

func openWithDEK(env *encryptedEnvelope, dek []byte) ([]byte, error) {
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil {
		return nil, err
	}
	ct, err := base64.StdEncoding.DecodeString(env.Ciphertext)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	aad := []byte(env.Provider + ":" + env.KeyID)
	return gcm.Open(nil, nonce, ct, aad)
}

// --- 1. Versioned Local Envelope Cipher (zero-downtime key rotation without Cloud KMS) ---

type VersionedLocalCipher struct {
	mu            sync.RWMutex
	activeVersion string
	keys          map[string][32]byte
}

func NewVersionedLocalCipher(activeVersion, secret string) *VersionedLocalCipher {
	if activeVersion == "" {
		activeVersion = "v1"
	}
	c := &VersionedLocalCipher{
		activeVersion: activeVersion,
		keys:          map[string][32]byte{},
	}
	c.keys[activeVersion] = sha256.Sum256([]byte(secret))
	return c
}

func (c *VersionedLocalCipher) AddKeyVersion(version, secret string, makeActive bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keys[version] = sha256.Sum256([]byte(secret))
	if makeActive {
		c.activeVersion = version
	}
}

func (c *VersionedLocalCipher) ActiveVersion() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.activeVersion
}

func (c *VersionedLocalCipher) Encrypt(plaintext []byte) ([]byte, error) {
	c.mu.RLock()
	ver := c.activeVersion
	kek := c.keys[ver]
	c.mu.RUnlock()

	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return nil, err
	}
	wrapped, err := aesGCMSeal(kek[:], dek)
	if err != nil {
		return nil, err
	}
	return sealWithDEK("local-kms", ver, dek, wrapped, plaintext)
}

func (c *VersionedLocalCipher) Decrypt(ciphertext []byte) ([]byte, error) {
	env, isEnv, err := parseEnvelope(ciphertext)
	if err != nil {
		return nil, err
	}
	if !isEnv {
		// Legacy raw AES-GCM fallback against any registered key.
		c.mu.RLock()
		defer c.mu.RUnlock()
		for _, k := range c.keys {
			if plain, err := aesGCMOpen(k[:], ciphertext); err == nil {
				return plain, nil
			}
		}
		return nil, errors.New("unable to decrypt legacy ciphertext with registered keys")
	}
	c.mu.RLock()
	kek, ok := c.keys[env.KeyID]
	c.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown local key version %q", env.KeyID)
	}
	wrapped, err := base64.StdEncoding.DecodeString(env.WrappedDEK)
	if err != nil {
		return nil, err
	}
	dek, err := aesGCMOpen(kek[:], wrapped)
	if err != nil {
		return nil, fmt.Errorf("unwrap DEK (%s): %w", env.KeyID, err)
	}
	return openWithDEK(env, dek)
}

// --- 2. AWS KMS Envelope Cipher (GenerateDataKey + Decrypt over SigV4 HTTP) ---

type AWSKMSConfig struct {
	KeyID        string // Key ARN, Key ID, or alias/name
	Region       string // e.g. us-east-1
	Endpoint     string // optional override for VPC endpoints or E2E simulator
	AccessKey    string
	SecretKey    string
	SessionToken string
	HTTPClient   *http.Client
}

type AWSKMSCipher struct {
	cfg AWSKMSConfig
	cl  *http.Client
}

func NewAWSKMSCipher(cfg AWSKMSConfig) (*AWSKMSCipher, error) {
	if strings.TrimSpace(cfg.KeyID) == "" {
		return nil, errors.New("aws kms keyId is required")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	cl := cfg.HTTPClient
	if cl == nil {
		cl = &http.Client{Timeout: 15 * time.Second}
	}
	return &AWSKMSCipher{cfg: cfg, cl: cl}, nil
}

func (a *AWSKMSCipher) endpoint() string {
	if a.cfg.Endpoint != "" {
		return strings.TrimRight(a.cfg.Endpoint, "/")
	}
	return fmt.Sprintf("https://kms.%s.amazonaws.com", a.cfg.Region)
}

func (a *AWSKMSCipher) kmsRequest(target string, reqBody map[string]any) ([]byte, error) {
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, a.endpoint()+"/", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", target)
	if a.cfg.AccessKey != "" && a.cfg.SecretKey != "" {
		sigv4.SignRequest(req, payload, a.cfg.Region, "kms", a.cfg.AccessKey, a.cfg.SecretKey, a.cfg.SessionToken, time.Now().UTC())
	}
	resp, err := a.cl.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("aws kms %s HTTP %d: %s", target, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

func (a *AWSKMSCipher) Encrypt(plaintext []byte) ([]byte, error) {
	raw, err := a.kmsRequest("TrentService.GenerateDataKey", map[string]any{
		"KeyId":   a.cfg.KeyID,
		"KeySpec": "AES_256",
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		KeyId          string `json:"KeyId"`
		Plaintext      string `json:"Plaintext"`
		CiphertextBlob string `json:"CiphertextBlob"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	dek, err := base64.StdEncoding.DecodeString(out.Plaintext)
	if err != nil || len(dek) != 32 {
		return nil, fmt.Errorf("aws kms returned invalid data key")
	}
	wrapped, err := base64.StdEncoding.DecodeString(out.CiphertextBlob)
	if err != nil {
		return nil, err
	}
	keyID := out.KeyId
	if keyID == "" {
		keyID = a.cfg.KeyID
	}
	return sealWithDEK("aws-kms", keyID, dek, wrapped, plaintext)
}

func (a *AWSKMSCipher) Decrypt(ciphertext []byte) ([]byte, error) {
	env, isEnv, err := parseEnvelope(ciphertext)
	if err != nil {
		return nil, err
	}
	if !isEnv || env.Provider != "aws-kms" {
		return nil, errors.New("ciphertext is not an aws-kms envelope")
	}
	raw, err := a.kmsRequest("TrentService.Decrypt", map[string]any{
		"CiphertextBlob": env.WrappedDEK,
		"KeyId":          env.KeyID,
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Plaintext string `json:"Plaintext"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	dek, err := base64.StdEncoding.DecodeString(out.Plaintext)
	if err != nil {
		return nil, err
	}
	return openWithDEK(env, dek)
}

// --- 3. GCP Cloud KMS Envelope Cipher (REST v1 encrypt / decrypt) ---

type GCPKMSConfig struct {
	KeyName     string // projects/<p>/locations/<l>/keyRings/<r>/cryptoKeys/<k>
	Endpoint    string // defaults to https://cloudkms.googleapis.com
	AccessToken string
	TokenFunc   func(ctx context.Context) (string, error)
	HTTPClient  *http.Client
}

type GCPKMSCipher struct {
	cfg GCPKMSConfig
	cl  *http.Client
}

func NewGCPKMSCipher(cfg GCPKMSConfig) (*GCPKMSCipher, error) {
	if strings.TrimSpace(cfg.KeyName) == "" {
		return nil, errors.New("gcp kms keyName is required")
	}
	cl := cfg.HTTPClient
	if cl == nil {
		cl = &http.Client{Timeout: 15 * time.Second}
	}
	return &GCPKMSCipher{cfg: cfg, cl: cl}, nil
}

func (g *GCPKMSCipher) endpoint() string {
	if g.cfg.Endpoint != "" {
		return strings.TrimRight(g.cfg.Endpoint, "/")
	}
	return "https://cloudkms.googleapis.com"
}

func (g *GCPKMSCipher) token(ctx context.Context) (string, error) {
	if g.cfg.TokenFunc != nil {
		return g.cfg.TokenFunc(ctx)
	}
	return g.cfg.AccessToken, nil
}

func (g *GCPKMSCipher) gcpRequest(action string, keyName string, body map[string]any) ([]byte, error) {
	payload, _ := json.Marshal(body)
	u := fmt.Sprintf("%s/v1/%s:%s", g.endpoint(), strings.TrimLeft(keyName, "/"), action)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok, err := g.token(req.Context()); err == nil && tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := g.cl.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("gcp kms %s HTTP %d: %s", action, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

func (g *GCPKMSCipher) Encrypt(plaintext []byte) ([]byte, error) {
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return nil, err
	}
	raw, err := g.gcpRequest("encrypt", g.cfg.KeyName, map[string]any{
		"plaintext": base64.StdEncoding.EncodeToString(dek),
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Ciphertext string `json:"ciphertext"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	wrapped, err := base64.StdEncoding.DecodeString(out.Ciphertext)
	if err != nil {
		return nil, err
	}
	return sealWithDEK("gcp-kms", g.cfg.KeyName, dek, wrapped, plaintext)
}

func (g *GCPKMSCipher) Decrypt(ciphertext []byte) ([]byte, error) {
	env, isEnv, err := parseEnvelope(ciphertext)
	if err != nil {
		return nil, err
	}
	if !isEnv || env.Provider != "gcp-kms" {
		return nil, errors.New("ciphertext is not a gcp-kms envelope")
	}
	raw, err := g.gcpRequest("decrypt", env.KeyID, map[string]any{
		"ciphertext": env.WrappedDEK,
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Plaintext string `json:"plaintext"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	dek, err := base64.StdEncoding.DecodeString(out.Plaintext)
	if err != nil {
		return nil, err
	}
	return openWithDEK(env, dek)
}

// --- Key Rotation on Vault ---

// RotationSummary reports how many encrypted records were re-wrapped during a key rotation.
type RotationSummary struct {
	SecretsRotated int `json:"secretsRotated"`
	TokensRotated  int `json:"tokensRotated"`
}

// RotateCipher decrypts all stored workspace secrets and end-user OAuth tokens with the
// Vault's current cipher, re-encrypts them with newCipher, installs newCipher as active,
// and persists the newly wrapped ciphertexts to Postgres and/or file storage.
func (v *Vault) RotateCipher(newCipher EnvelopeCipher) (RotationSummary, error) {
	if newCipher == nil {
		return RotationSummary{}, errors.New("new cipher is required")
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	oldCipher, oldLocal, oldMaster := v.customCipher, v.localKeys, v.masterKey
	decryptOld := func(ct []byte) ([]byte, error) {
		return decryptChain(oldCipher, oldLocal, oldMaster, ct)
	}

	newSecrets := make(map[string]encryptedSecret, len(v.secrets))
	for name, rec := range v.secrets {
		plain, err := decryptOld(rec.Ciphertext)
		if err != nil {
			return RotationSummary{}, fmt.Errorf("rotate secret %q: decrypt failed: %w", name, err)
		}
		ct, err := newCipher.Encrypt(plain)
		if err != nil {
			return RotationSummary{}, fmt.Errorf("rotate secret %q: encrypt failed: %w", name, err)
		}
		rec.Ciphertext = ct
		rec.UpdatedAt = time.Now().UTC()
		newSecrets[name] = rec
	}

	newTokens := make(map[string]encryptedRecord, len(v.tokens))
	for k, rec := range v.tokens {
		plain, err := decryptOld(rec.Ciphertext)
		if err != nil {
			return RotationSummary{}, fmt.Errorf("rotate token %q: decrypt failed: %w", k, err)
		}
		ct, err := newCipher.Encrypt(plain)
		if err != nil {
			return RotationSummary{}, fmt.Errorf("rotate token %q: encrypt failed: %w", k, err)
		}
		rec.Ciphertext = ct
		newTokens[k] = rec
	}

	if v.db != nil {
		tx, err := v.db.Begin()
		if err != nil {
			return RotationSummary{}, err
		}
		for name, rec := range newSecrets {
			if _, err := tx.Exec(`UPDATE workspace_secrets SET ciphertext=$1, updated_at=$2 WHERE name=$3`, rec.Ciphertext, rec.UpdatedAt, name); err != nil {
				_ = tx.Rollback()
				return RotationSummary{}, err
			}
		}
		for k, rec := range newTokens {
			parts := strings.SplitN(k, "|", 2)
			if len(parts) == 2 {
				if _, err := tx.Exec(`UPDATE oauth_connections SET ciphertext=$1, updated_at=NOW() WHERE end_user_id=$2 AND provider=$3`, rec.Ciphertext, parts[0], parts[1]); err != nil {
					_ = tx.Rollback()
					return RotationSummary{}, err
				}
			}
		}
		if err := tx.Commit(); err != nil {
			return RotationSummary{}, err
		}
	}

	v.secrets = newSecrets
	v.tokens = newTokens
	v.customCipher = newCipher
	v.devKey = false
	if err := v.persistFileLocked(); err != nil {
		return RotationSummary{}, err
	}

	return RotationSummary{
		SecretsRotated: len(newSecrets),
		TokensRotated:  len(newTokens),
	}, nil
}

// SetLocalKeyring installs the versioned local keyring used to decrypt
// local-kms envelopes and as the only allowed target of RotateToLocalKey.
func (v *Vault) SetLocalKeyring(c *VersionedLocalCipher) {
	v.mu.Lock()
	v.localKeys = c
	v.mu.Unlock()
}

// HasLocalKeyVersion reports whether the boot-time keyring holds version.
func (v *Vault) HasLocalKeyVersion(version string) bool {
	v.mu.RLock()
	lk := v.localKeys
	v.mu.RUnlock()
	if lk == nil {
		return false
	}
	lk.mu.RLock()
	defer lk.mu.RUnlock()
	_, ok := lk.keys[version]
	return ok
}

// RotateToLocalKey re-encrypts everything under a key version that was loaded
// at boot from YAAF_VAULT_KEYS. Rotation only ever targets keys every replica
// (and every restart) can load, so rotated records stay readable.
func (v *Vault) RotateToLocalKey(version string) (RotationSummary, error) {
	v.mu.RLock()
	lk := v.localKeys
	v.mu.RUnlock()
	if lk == nil {
		return RotationSummary{}, errors.New("no local keyring configured: set YAAF_VAULT_KEYS on every replica and restart before rotating")
	}
	lk.mu.RLock()
	_, ok := lk.keys[version]
	lk.mu.RUnlock()
	if !ok {
		return RotationSummary{}, fmt.Errorf("key version %q is not in YAAF_VAULT_KEYS", version)
	}
	// Rotate onto a copy so a failed rotation leaves the live keyring as it was.
	target := &VersionedLocalCipher{activeVersion: version, keys: map[string][32]byte{}}
	lk.mu.RLock()
	for k, key := range lk.keys {
		target.keys[k] = key
	}
	lk.mu.RUnlock()
	sum, err := v.RotateCipher(target)
	if err != nil {
		return sum, err
	}
	v.mu.Lock()
	v.localKeys = target
	v.mu.Unlock()
	return sum, nil
}

// ParseLocalKeyring parses YAAF_VAULT_KEYS ("v2=secret,v3=secret") into a
// keyring whose active version is active (or the last listed when empty).
func ParseLocalKeyring(spec, active string) (*VersionedLocalCipher, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	c := &VersionedLocalCipher{keys: map[string][32]byte{}}
	last := ""
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		ver, secret, ok := strings.Cut(part, "=")
		ver, secret = strings.TrimSpace(ver), strings.TrimSpace(secret)
		if !ok || ver == "" || len(secret) < 16 {
			return nil, fmt.Errorf("YAAF_VAULT_KEYS entry %q must be version=secret with a secret of at least 16 characters", ver)
		}
		c.keys[ver] = sha256.Sum256([]byte(secret))
		last = ver
	}
	if last == "" {
		return nil, nil
	}
	active = strings.TrimSpace(active)
	if active == "" {
		active = last
	}
	if _, ok := c.keys[active]; !ok {
		return nil, fmt.Errorf("YAAF_VAULT_ACTIVE_KEY %q is not in YAAF_VAULT_KEYS", active)
	}
	c.activeVersion = active
	return c, nil
}

// ConfigureKMSFromEnv attaches an AWS KMS or GCP Cloud KMS EnvelopeCipher when
// YAAF_KMS_PROVIDER ("aws" | "gcp") is configured in the environment.
//
// It also loads the versioned local keyring from YAAF_VAULT_KEYS
// ("v2=secret,v3=secret", active version from YAAF_VAULT_ACTIVE_KEY or the last
// listed). With no KMS provider, a keyring becomes the active cipher. Every
// replica must get the same YAAF_VAULT_KEYS.
func (v *Vault) ConfigureKMSFromEnv() (string, error) {
	lk, err := ParseLocalKeyring(os.Getenv("YAAF_VAULT_KEYS"), os.Getenv("YAAF_VAULT_ACTIVE_KEY"))
	if err != nil {
		return "", err
	}
	if lk != nil {
		v.SetLocalKeyring(lk)
	}
	if strings.TrimSpace(os.Getenv("YAAF_KMS_PROVIDER")) == "" && lk != nil {
		v.SetCipher(lk)
		return "local-kms " + lk.ActiveVersion(), nil
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("YAAF_KMS_PROVIDER"))) {
	case "":
		return "", nil
	case "aws":
		c, err := NewAWSKMSCipher(AWSKMSConfig{
			KeyID:        os.Getenv("YAAF_AWS_KMS_KEY_ID"),
			Region:       os.Getenv("AWS_REGION"),
			Endpoint:     os.Getenv("YAAF_AWS_KMS_ENDPOINT"),
			AccessKey:    os.Getenv("AWS_ACCESS_KEY_ID"),
			SecretKey:    os.Getenv("AWS_SECRET_ACCESS_KEY"),
			SessionToken: os.Getenv("AWS_SESSION_TOKEN"),
		})
		if err != nil {
			return "", err
		}
		v.SetCipher(c)
		return "aws-kms", nil
	case "gcp":
		c, err := NewGCPKMSCipher(GCPKMSConfig{
			KeyName:     os.Getenv("YAAF_GCP_KMS_KEY_NAME"),
			Endpoint:    os.Getenv("YAAF_GCP_KMS_ENDPOINT"),
			AccessToken: os.Getenv("YAAF_GCP_KMS_ACCESS_TOKEN"),
		})
		if err != nil {
			return "", err
		}
		v.SetCipher(c)
		return "gcp-kms", nil
	default:
		return "", fmt.Errorf("unsupported YAAF_KMS_PROVIDER %q (expected aws or gcp)", os.Getenv("YAAF_KMS_PROVIDER"))
	}
}

func aesGCMSeal(key, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

func aesGCMOpen(key, ciphertext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(ciphertext) < ns {
		return nil, errors.New("invalid ciphertext")
	}
	return gcm.Open(nil, ciphertext[:ns], ciphertext[ns:], nil)
}
