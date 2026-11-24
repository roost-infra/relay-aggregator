package serviceauth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func Nonce() (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(nonce[:]), nil
}

func Sign(req *http.Request, body []byte, service, secret, path, nonce string, now time.Time) {
	timestamp := strconv.FormatInt(now.Unix(), 10)
	digest := sha256.Sum256(body)
	canonical := strings.Join([]string{service, timestamp, nonce, req.Method, path, hex.EncodeToString(digest[:])}, "\n")
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(canonical))
	req.Header.Set("X-Roost-Service", service)
	req.Header.Set("X-Roost-Timestamp", timestamp)
	req.Header.Set("X-Roost-Nonce", nonce)
	req.Header.Set("X-Roost-Signature", hex.EncodeToString(mac.Sum(nil)))
}
