// Package kms answers KMS Encrypt, Decrypt, GenerateDataKey and DescribeKey
// with AES-256-GCM under a key kept in the data directory, so values the
// code encrypts locally decrypt again after a restart. Ciphertext produced by
// real KMS (data copied from sandbox) cannot be decrypted here.
package kms

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

var magic = []byte("LAWSKMS1")

// API serves the KMS JSON protocol (X-Amz-Target: TrentService.*).
type API struct {
	Region  string
	Account string
	master  []byte
}

// New loads (or creates) the master key under dir.
func New(dir, region, account string) (*API, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "master.key")
	key, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		if err := os.WriteFile(path, key, 0o600); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else if len(key) != 32 {
		return nil, fmt.Errorf("%s is not a 32-byte key", path)
	}
	return &API{Region: region, Account: account, master: key}, nil
}

type kmsError struct {
	code, message string
}

func (e *kmsError) Error() string { return e.code + ": " + e.message }

// keyARN turns whatever the code passed (id, alias, ARN) into an ARN.
func (a *API) keyARN(keyID string) string {
	if strings.HasPrefix(keyID, "arn:") {
		return keyID
	}
	if strings.HasPrefix(keyID, "alias/") {
		return fmt.Sprintf("arn:aws:kms:%s:%s:%s", a.Region, a.Account, keyID)
	}
	return fmt.Sprintf("arn:aws:kms:%s:%s:key/%s", a.Region, a.Account, keyID)
}

func (a *API) dataKey(keyARN string) []byte {
	mac := hmac.New(sha256.New, a.master)
	mac.Write([]byte(keyARN))
	return mac.Sum(nil)
}

// aad is the encryption context as additional authenticated data, in
// a canonical order so the same map always authenticates.
func aad(ctx map[string]string) []byte {
	keys := make([]string, 0, len(ctx))
	for k := range ctx {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b bytes.Buffer
	for _, k := range keys {
		fmt.Fprintf(&b, "%d:%s=%d:%s;", len(k), k, len(ctx[k]), ctx[k])
	}
	return b.Bytes()
}

// Encrypt returns a blob: magic | len(arn) | arn | nonce | sealed.
func (a *API) Encrypt(keyID string, plaintext []byte, ctx map[string]string) ([]byte, string, error) {
	if keyID == "" {
		return nil, "", &kmsError{"ValidationException", "KeyId is required"}
	}
	if len(plaintext) == 0 || len(plaintext) > 4096 {
		return nil, "", &kmsError{"ValidationException", "Plaintext must be 1 to 4096 bytes"}
	}
	arn := a.keyARN(keyID)
	gcm, err := newGCM(a.dataKey(arn))
	if err != nil {
		return nil, "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, "", err
	}
	var blob bytes.Buffer
	blob.Write(magic)
	_ = binary.Write(&blob, binary.BigEndian, uint16(len(arn)))
	blob.WriteString(arn)
	blob.Write(nonce)
	blob.Write(gcm.Seal(nil, nonce, plaintext, aad(ctx)))
	return blob.Bytes(), arn, nil
}

// Decrypt reverses Encrypt.
func (a *API) Decrypt(blob []byte, keyID string, ctx map[string]string) ([]byte, string, error) {
	invalid := &kmsError{"InvalidCiphertextException", "The ciphertext is not one localaws produced (data encrypted by real KMS cannot be decrypted locally), or the encryption context does not match."}
	r := bytes.NewReader(blob)
	head := make([]byte, len(magic))
	if _, err := io.ReadFull(r, head); err != nil || !bytes.Equal(head, magic) {
		return nil, "", invalid
	}
	var n uint16
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return nil, "", invalid
	}
	arnBytes := make([]byte, n)
	if _, err := io.ReadFull(r, arnBytes); err != nil {
		return nil, "", invalid
	}
	arn := string(arnBytes)
	if keyID != "" && a.keyARN(keyID) != arn {
		return nil, "", &kmsError{"IncorrectKeyException", "The key ID in the request does not identify the key that encrypted the ciphertext."}
	}
	gcm, err := newGCM(a.dataKey(arn))
	if err != nil {
		return nil, "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(r, nonce); err != nil {
		return nil, "", invalid
	}
	sealed, _ := io.ReadAll(r)
	plaintext, err := gcm.Open(nil, nonce, sealed, aad(ctx))
	if err != nil {
		return nil, "", invalid
	}
	return plaintext, arn, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	action := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "TrentService.")
	var req struct {
		KeyID             string            `json:"KeyId"`
		Plaintext         []byte            `json:"Plaintext"`
		CiphertextBlob    []byte            `json:"CiphertextBlob"`
		EncryptionContext map[string]string `json:"EncryptionContext"`
		KeySpec           string            `json:"KeySpec"`
		NumberOfBytes     int               `json:"NumberOfBytes"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil && err != io.EOF {
		writeError(w, &kmsError{"SerializationException", err.Error()})
		return
	}
	switch action {
	case "Encrypt":
		blob, arn, err := a.Encrypt(req.KeyID, req.Plaintext, req.EncryptionContext)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"CiphertextBlob": blob, "KeyId": arn, "EncryptionAlgorithm": "SYMMETRIC_DEFAULT"})
	case "Decrypt":
		plaintext, arn, err := a.Decrypt(req.CiphertextBlob, req.KeyID, req.EncryptionContext)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"Plaintext": plaintext, "KeyId": arn, "EncryptionAlgorithm": "SYMMETRIC_DEFAULT"})
	case "GenerateDataKey":
		size := req.NumberOfBytes
		switch req.KeySpec {
		case "AES_256":
			size = 32
		case "AES_128":
			size = 16
		}
		if size <= 0 || size > 1024 {
			writeError(w, &kmsError{"ValidationException", "Specify KeySpec or NumberOfBytes"})
			return
		}
		plaintext := make([]byte, size)
		_, _ = rand.Read(plaintext)
		blob, arn, err := a.Encrypt(req.KeyID, plaintext, req.EncryptionContext)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"CiphertextBlob": blob, "Plaintext": plaintext, "KeyId": arn})
	case "DescribeKey":
		arn := a.keyARN(req.KeyID)
		writeJSON(w, map[string]any{"KeyMetadata": map[string]any{
			"KeyId": arn[strings.LastIndex(arn, "/")+1:], "Arn": arn, "Enabled": true, "KeyState": "Enabled",
			"KeyUsage": "ENCRYPT_DECRYPT", "KeySpec": "SYMMETRIC_DEFAULT", "Origin": "AWS_KMS", "AWSAccountId": a.Account,
		}})
	default:
		writeError(w, &kmsError{"UnsupportedOperationException", "localaws implements Encrypt, Decrypt, GenerateDataKey and DescribeKey"})
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	var ke *kmsError
	if !errors.As(err, &ke) {
		ke = &kmsError{"KMSInternalException", err.Error()}
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.Header().Set("x-amzn-ErrorType", ke.code)
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"__type": ke.code, "message": ke.message})
}
