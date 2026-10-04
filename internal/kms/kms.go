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
	"encoding/hex"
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

// keyARN turns whatever the code passed (key id, key ARN, alias name or
// alias ARN) into the key ARN, which is what KMS reports as KeyId in every
// response. With no aliases to look up, an alias stands for a key whose id
// is derived from the alias, so it is the same after a restart.
func (a *API) keyARN(keyID string) string {
	partition, region, account, resource := "aws", a.Region, a.Account, keyID
	if parts := strings.SplitN(keyID, ":", 6); len(parts) == 6 && parts[0] == "arn" {
		partition, region, account, resource = parts[1], parts[3], parts[4], parts[5]
	}
	switch {
	case strings.HasPrefix(resource, "alias/"):
		sum := sha256.Sum256([]byte(region + ":" + account + ":" + resource))
		h := hex.EncodeToString(sum[:16])
		resource = fmt.Sprintf("key/%s-%s-%s-%s-%s", h[:8], h[8:12], h[12:16], h[16:20], h[20:])
	case !strings.HasPrefix(resource, "key/"):
		resource = "key/" + resource
	}
	return fmt.Sprintf("arn:%s:kms:%s:%s:%s", partition, region, account, resource)
}

// keyMaterialID stands for the 64-hex-digit KeyMaterialId KMS returns for a
// symmetric key.
func (a *API) keyMaterialID(keyARN string) string {
	mac := hmac.New(sha256.New, a.master)
	mac.Write([]byte("key-material:" + keyARN))
	return hex.EncodeToString(mac.Sum(nil))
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
	if len(blob) == 0 || len(blob) > 6144 {
		return nil, "", &kmsError{"ValidationException", "CiphertextBlob must be 1 to 6144 bytes"}
	}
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
	// Blobs written before aliases resolved to a key hold the alias ARN.
	stored := string(arnBytes)
	arn := a.keyARN(stored)
	if keyID != "" && a.keyARN(keyID) != arn {
		return nil, "", &kmsError{"IncorrectKeyException", "The key ID in the request does not identify the key that encrypted the ciphertext."}
	}
	gcm, err := newGCM(a.dataKey(stored))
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
		KeyID               string            `json:"KeyId"`
		Plaintext           []byte            `json:"Plaintext"`
		CiphertextBlob      []byte            `json:"CiphertextBlob"`
		EncryptionContext   map[string]string `json:"EncryptionContext"`
		EncryptionAlgorithm string            `json:"EncryptionAlgorithm"`
		KeySpec             string            `json:"KeySpec"`
		NumberOfBytes       *int              `json:"NumberOfBytes"`
		DryRun              bool              `json:"DryRun"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil && err != io.EOF {
		writeError(w, &kmsError{"SerializationException", err.Error()})
		return
	}
	if len(req.KeyID) > 2048 {
		writeError(w, &kmsError{"ValidationException", "KeyId must be at most 2048 characters"})
		return
	}
	var out map[string]any
	var err error
	switch action {
	case "Encrypt":
		if err = checkAlgorithm(req.EncryptionAlgorithm); err != nil {
			break
		}
		var blob []byte
		var arn string
		if blob, arn, err = a.Encrypt(req.KeyID, req.Plaintext, req.EncryptionContext); err == nil {
			out = map[string]any{"CiphertextBlob": blob, "KeyId": arn, "EncryptionAlgorithm": "SYMMETRIC_DEFAULT"}
		}
	case "Decrypt":
		if err = checkAlgorithm(req.EncryptionAlgorithm); err != nil {
			break
		}
		var plaintext []byte
		var arn string
		if plaintext, arn, err = a.Decrypt(req.CiphertextBlob, req.KeyID, req.EncryptionContext); err == nil {
			out = map[string]any{"Plaintext": plaintext, "KeyId": arn, "KeyMaterialId": a.keyMaterialID(arn), "EncryptionAlgorithm": "SYMMETRIC_DEFAULT"}
		}
	case "GenerateDataKey":
		var size int
		if size, err = dataKeySize(req.KeySpec, req.NumberOfBytes); err != nil {
			break
		}
		plaintext := make([]byte, size)
		_, _ = rand.Read(plaintext)
		var blob []byte
		var arn string
		if blob, arn, err = a.Encrypt(req.KeyID, plaintext, req.EncryptionContext); err == nil {
			out = map[string]any{"CiphertextBlob": blob, "Plaintext": plaintext, "KeyId": arn, "KeyMaterialId": a.keyMaterialID(arn)}
		}
	case "DescribeKey":
		arn := a.keyARN(req.KeyID)
		out = map[string]any{"KeyMetadata": map[string]any{
			"KeyId": arn[strings.LastIndex(arn, "/")+1:], "Arn": arn, "Enabled": true, "KeyState": "Enabled",
			"KeyUsage": "ENCRYPT_DECRYPT", "KeySpec": "SYMMETRIC_DEFAULT", "Origin": "AWS_KMS", "AWSAccountId": a.Account,
		}}
	default:
		err = &kmsError{"UnsupportedOperationException", "localaws implements Encrypt, Decrypt, GenerateDataKey and DescribeKey"}
	}
	switch {
	case err != nil:
		writeError(w, err)
	case req.DryRun:
		// A dry run that would have succeeded answers with this error.
		writeError(w, &kmsError{"DryRunOperationException", "The request was rejected because the DryRun parameter was specified."})
	default:
		writeJSON(w, out)
	}
}

// checkAlgorithm accepts the one algorithm a symmetric key supports.
func checkAlgorithm(algorithm string) error {
	switch algorithm {
	case "", "SYMMETRIC_DEFAULT":
		return nil
	case "RSAES_OAEP_SHA_1", "RSAES_OAEP_SHA_256", "SM2PKE":
		return &kmsError{"InvalidKeyUsageException", algorithm + " is not valid for a symmetric encryption KMS key"}
	}
	return &kmsError{"ValidationException", "EncryptionAlgorithm must be SYMMETRIC_DEFAULT, RSAES_OAEP_SHA_1, RSAES_OAEP_SHA_256 or SM2PKE"}
}

// dataKeySize applies GenerateDataKey's rule: KeySpec or NumberOfBytes
// (1 to 1024), not both.
func dataKeySize(keySpec string, numberOfBytes *int) (int, error) {
	switch {
	case keySpec != "" && numberOfBytes != nil:
		return 0, &kmsError{"ValidationException", "Specify either KeySpec or NumberOfBytes, not both"}
	case keySpec == "AES_256":
		return 32, nil
	case keySpec == "AES_128":
		return 16, nil
	case keySpec != "":
		return 0, &kmsError{"ValidationException", "KeySpec must be AES_256 or AES_128"}
	case numberOfBytes == nil:
		return 0, &kmsError{"ValidationException", "Specify either KeySpec or NumberOfBytes"}
	case *numberOfBytes < 1 || *numberOfBytes > 1024:
		return 0, &kmsError{"ValidationException", "NumberOfBytes must be 1 to 1024"}
	}
	return *numberOfBytes, nil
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
	status := http.StatusBadRequest
	switch ke.code {
	case "KMSInternalException", "DependencyTimeoutException", "KeyUnavailableException":
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.Header().Set("x-amzn-ErrorType", ke.code)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"__type": ke.code, "message": ke.message})
}
