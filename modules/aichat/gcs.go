package aichat

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	gcsBucket   = "aidatax"
	gcsMaxBytes = 80 << 20
)

var gcsHTTP = &http.Client{Timeout: 60 * time.Second}

func gcsObjectName(chatID int64, msgID int32, fileName string) string {
	base := filepath.Base(fileName)
	base = strings.TrimSpace(base)
	base = strings.ReplaceAll(base, "/", "_")
	if base == "" || base == "." || base == string(filepath.Separator) {
		base = "file"
	}
	return fmt.Sprintf("%d/%d/%s", chatID, msgID, base)
}

func gcsURI(object string) string {
	return "gs://" + gcsBucket + "/" + object
}

func gcsObjectFromURI(uri string) string {
	return strings.TrimPrefix(uri, "gs://"+gcsBucket+"/")
}

func gcsAuth(ctx context.Context) (string, error) {
	if vertexCreds == nil {
		return "", fmt.Errorf("vertex credentials not initialized")
	}
	tok, err := vertexCreds.Token(ctx)
	if err != nil {
		return "", err
	}
	typ := tok.Type
	if typ == "" {
		typ = "Bearer"
	}
	return typ + " " + tok.Value, nil
}

func gcsUpload(ctx context.Context, object, mime string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", fmt.Errorf("empty file")
	}
	if int64(len(data)) > gcsMaxBytes {
		return "", fmt.Errorf("file too large (%d bytes)", len(data))
	}
	if mime == "" {
		mime = "application/octet-stream"
	}
	auth, err := gcsAuth(ctx)
	if err != nil {
		return "", err
	}
	u := fmt.Sprintf("https://storage.googleapis.com/upload/storage/v1/b/%s/o?uploadType=media&name=%s",
		gcsBucket, url.QueryEscape(object))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", mime)
	resp, err := gcsHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Overwrite needs storage.objects.delete; if the object is already there, reuse it.
		if (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusConflict) && gcsObjectExists(ctx, gcsURI(object)) {
			log.Printf("[AiChat] GCS object already exists, reusing gs://%s/%s", gcsBucket, object)
			return gcsURI(object), nil
		}
		return "", fmt.Errorf("gcs upload %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	uri := gcsURI(object)
	log.Printf("[AiChat] GCS uploaded %s (%d bytes, %s)", uri, len(data), mime)
	return uri, nil
}

func gcsObjectExists(ctx context.Context, uri string) bool {
	if uri == "" || !strings.HasPrefix(uri, "gs://"+gcsBucket+"/") {
		return false
	}
	object := gcsObjectFromURI(uri)
	if object == "" || object == uri {
		return false
	}
	auth, err := gcsAuth(ctx)
	if err != nil {
		log.Printf("[AiChat] GCS auth for exists check failed: %v", err)
		return false
	}
	u := fmt.Sprintf("https://storage.googleapis.com/storage/v1/b/%s/o/%s", gcsBucket, url.PathEscape(object))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", auth)
	resp, err := gcsHTTP.Do(req)
	if err != nil {
		log.Printf("[AiChat] GCS exists check failed: %v", err)
		return false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 2048))
	return resp.StatusCode == http.StatusOK
}

func fileProbablyLive(uploadedAt time.Time) bool {
	return time.Since(uploadedAt) < 20*time.Hour
}

func fileDefinitelyExpired(uploadedAt time.Time) bool {
	return time.Since(uploadedAt) > 24*time.Hour
}

// Service account identity, used to sign public GCS links.
var (
	saEmail string
	saKey   *rsa.PrivateKey
)

func loadSigner(credsJSON []byte) {
	var sa struct {
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
	}
	if err := json.Unmarshal(credsJSON, &sa); err != nil || sa.ClientEmail == "" {
		log.Printf("[AiChat] GCS signer: no client_email in credentials")
		return
	}
	block, _ := pem.Decode([]byte(sa.PrivateKey))
	if block == nil {
		log.Printf("[AiChat] GCS signer: private key is not PEM")
		return
	}
	var key any
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		if key, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
			log.Printf("[AiChat] GCS signer: %v", err)
			return
		}
	}
	rk, ok := key.(*rsa.PrivateKey)
	if !ok {
		log.Printf("[AiChat] GCS signer: key is not RSA")
		return
	}
	saEmail, saKey = sa.ClientEmail, rk
}

var gcsUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// gcsSafeName keeps only characters that need no escaping in a signed URL.
func gcsSafeName(name string) string {
	n := strings.Trim(gcsUnsafe.ReplaceAllString(filepath.Base(name), "_"), "._")
	if n == "" {
		n = "file"
	}
	if len(n) > 120 {
		n = n[len(n)-120:]
	}
	return n
}

// gcsSignedURL returns a V4 signed GET link anyone can open until ttl passes (max 7 days).
// object must contain only [A-Za-z0-9._-/].
func gcsSignedURL(object string, ttl time.Duration) (string, error) {
	if saKey == nil {
		return "", fmt.Errorf("gcs signer not initialized")
	}
	if ttl > 7*24*time.Hour {
		ttl = 7 * 24 * time.Hour
	}
	const host = "storage.googleapis.com"
	now := time.Now().UTC()
	stamp := now.Format("20060102T150405Z")
	scope := now.Format("20060102") + "/auto/storage/goog4_request"
	q := url.Values{}
	q.Set("X-Goog-Algorithm", "GOOG4-RSA-SHA256")
	q.Set("X-Goog-Credential", saEmail+"/"+scope)
	q.Set("X-Goog-Date", stamp)
	q.Set("X-Goog-Expires", fmt.Sprint(int(ttl.Seconds())))
	q.Set("X-Goog-SignedHeaders", "host")
	query := strings.ReplaceAll(q.Encode(), "+", "%20")
	path := "/" + gcsBucket + "/" + object
	canonical := strings.Join([]string{"GET", path, query, "host:" + host, "", "host", "UNSIGNED-PAYLOAD"}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	toSign := strings.Join([]string{"GOOG4-RSA-SHA256", stamp, scope, hex.EncodeToString(sum[:])}, "\n")
	digest := sha256.Sum256([]byte(toSign))
	sig, err := rsa.SignPKCS1v15(rand.Reader, saKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return "https://" + host + path + "?" + query + "&X-Goog-Signature=" + hex.EncodeToString(sig), nil
}

const gcsPublicMaxBytes = 1 << 30

// PublicUploadFile streams a local file into the bucket under prefix/name and
// returns an https link that works without auth until ttl passes.
func PublicUploadFile(ctx context.Context, prefix, name, mime, filePath string, ttl time.Duration) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if st.Size() == 0 {
		return "", fmt.Errorf("empty file")
	}
	if st.Size() > gcsPublicMaxBytes {
		return "", fmt.Errorf("file too large (%d bytes)", st.Size())
	}
	mime = normalizeMIME(mime, name)
	if mime == "" {
		mime = "application/octet-stream"
	}
	object := strings.Trim(prefix, "/") + "/" + gcsSafeName(name)
	auth, err := gcsAuth(ctx)
	if err != nil {
		return "", err
	}
	u := fmt.Sprintf("https://storage.googleapis.com/upload/storage/v1/b/%s/o?uploadType=media&name=%s",
		gcsBucket, url.QueryEscape(object))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, f)
	if err != nil {
		return "", err
	}
	req.ContentLength = st.Size()
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", mime)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// No delete permission means no overwrite; an object already there is the same file.
		reuse := (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusConflict) && gcsObjectExists(ctx, gcsURI(object))
		if !reuse {
			return "", fmt.Errorf("gcs upload %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
	}
	log.Printf("[AiChat] GCS public upload %s (%d bytes, %s)", gcsURI(object), st.Size(), mime)
	return gcsSignedURL(object, ttl)
}

// gcsDownload reads an object of ours back, up to max bytes.
func gcsDownload(ctx context.Context, uri string, max int64) ([]byte, error) {
	object := gcsObjectFromURI(uri)
	if object == "" || object == uri {
		return nil, fmt.Errorf("not a %s object: %s", gcsBucket, uri)
	}
	auth, err := gcsAuth(ctx)
	if err != nil {
		return nil, err
	}
	u := fmt.Sprintf("https://storage.googleapis.com/storage/v1/b/%s/o/%s?alt=media", gcsBucket, url.PathEscape(object))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", auth)
	resp, err := gcsHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gcs get %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("object larger than %d bytes", max)
	}
	return data, nil
}
